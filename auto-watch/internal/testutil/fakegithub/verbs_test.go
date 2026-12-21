package fakegithub_test

import (
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

func TestVerbs(t *testing.T) {
	type S = *fakegithub.Server
	review := func(state string) func(S) (fakegithub.PR, error) {
		return func(s S) (fakegithub.PR, error) {
			return s.Review(owner, repo, 1, fakegithub.ReviewOptions{Author: "rev", State: state})
		}
	}
	closeIt := func(s S) (fakegithub.PR, error) { return s.Close(owner, repo, 1, "") }
	cases := []struct {
		name string
		// setup runs before the verb under test; its effects are the baseline.
		setup func(S) (fakegithub.PR, error)
		verb  func(S) (fakegithub.PR, error)
		// added is what the verb appends to the timeline.
		added      []string
		state      string
		merged     bool
		headMoved  bool
		wantClosed bool // closed_at set
	}{
		{name: "push commit", verb: func(s S) (fakegithub.PR, error) {
			return s.PushCommit(owner, repo, 1, fakegithub.CommitOptions{Message: "more"})
		}, added: []string{"committed"}, state: "open", headMoved: true},
		{name: "approve", verb: review(fakegithub.ReviewApproved), added: []string{"reviewed:approved"}, state: "open"},
		{name: "request changes", verb: review(fakegithub.ReviewChangesRequested), added: []string{"reviewed:changes_requested"}, state: "open"},
		{name: "review comment", verb: review(fakegithub.ReviewCommented), added: []string{"reviewed:commented"}, state: "open"},
		{name: "comment", verb: func(s S) (fakegithub.PR, error) {
			return s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev", Body: "hi"})
		}, added: []string{"commented"}, state: "open"},
		{name: "merge", verb: func(s S) (fakegithub.PR, error) { return s.Merge(owner, repo, 1, "") },
			added: []string{"merged", "closed"}, state: "closed", merged: true, wantClosed: true},
		{name: "close", verb: closeIt, added: []string{"closed"}, state: "closed", wantClosed: true},
		{name: "reopen", setup: closeIt, verb: func(s S) (fakegithub.PR, error) { return s.Reopen(owner, repo, 1, "") },
			added: []string{"reopened"}, state: "open"},
		{name: "delete head branch of a closed PR", setup: closeIt,
			verb:  func(s S) (fakegithub.PR, error) { return s.DeleteHeadBranch(owner, repo, 1, "") },
			added: []string{"head_ref_deleted"}, state: "closed", wantClosed: true},
		{name: "delete head branch of an open PR closes it",
			verb:  func(s S) (fakegithub.PR, error) { return s.DeleteHeadBranch(owner, repo, 1, "") },
			added: []string{"closed", "head_ref_deleted"}, state: "closed", wantClosed: true},
		{name: "comment on a closed PR", setup: closeIt, verb: func(s S) (fakegithub.PR, error) {
			return s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev"})
		}, added: []string{"commented"}, state: "closed", wantClosed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := seed(t)
			if tc.setup != nil {
				mustPR(t)(tc.setup(s))
			}
			before := mustPR(t)(s.GetPR(owner, repo, 1))
			beforeKinds := timelineKinds(t, s, "1")
			at := s.Now()

			mustPR(t)(tc.verb(s))

			// The timeline gains exactly the verb's entries, in order.
			want := append(append([]string{}, beforeKinds...), tc.added...)
			if got := timelineKinds(t, s, "1"); !reflect.DeepEqual(got, want) {
				t.Errorf("timeline = %v, want %v", got, want)
			}
			// The PR shows up in exactly the list its state says, with the
			// time of the verb as updated_at.
			other := map[string]string{"open": "closed", "closed": "open"}[tc.state]
			if got := numbers(listPulls(t, s, "state="+other)); len(got) != 0 {
				t.Errorf("state=%s list = %v, want empty", other, got)
			}
			listed := listPulls(t, s, "state="+tc.state)
			if len(listed) != 1 {
				t.Fatalf("state=%s list = %v, want PR 1", tc.state, numbers(listed))
			}
			if want := at.Format(time.RFC3339); listed[0].UpdatedAt != want {
				t.Errorf("updated_at = %s, want %s (was %s)", listed[0].UpdatedAt, want, before.UpdatedAt.Format(time.RFC3339))
			}
			if !at.After(before.UpdatedAt) {
				t.Fatalf("test bug: the clock did not move between verbs")
			}
			var detail pull
			get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls/1").decode(t, &detail)
			if detail.State != tc.state || detail.Merged != tc.merged {
				t.Errorf("state, merged = %s, %v; want %s, %v", detail.State, detail.Merged, tc.state, tc.merged)
			}
			if (detail.ClosedAt != nil) != tc.wantClosed || (detail.MergedAt != nil) != tc.merged {
				t.Errorf("closed_at, merged_at = %v, %v; want set: %v, %v", detail.ClosedAt, detail.MergedAt, tc.wantClosed, tc.merged)
			}
			if moved := detail.Head.SHA != before.HeadSHA; moved != tc.headMoved {
				t.Errorf("head moved = %v, want %v", moved, tc.headMoved)
			}
		})
	}
}

func TestOpenPR(t *testing.T) {
	s := seed(t)
	draft := mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "second", Head: "other", Author: "dev", Draft: true}))
	if draft.Number != 2 || !draft.Draft || draft.BaseRef != "main" || draft.Author != "dev" {
		t.Errorf("opened %+v", draft)
	}
	if got := timelineKinds(t, s, "2"); !reflect.DeepEqual(got, []string{"committed"}) {
		t.Errorf("timeline of a new PR = %v, want one commit", got)
	}
	listed := listPulls(t, s, "state=open&sort=created&direction=asc")
	if !reflect.DeepEqual(numbers(listed), []int{1, 2}) || !listed[1].Draft || listed[1].Head.SHA != draft.HeadSHA {
		t.Errorf("list = %+v", listed)
	}
}

func TestTimelineIDsAreStableAndUnique(t *testing.T) {
	s := seed(t)
	mustPR(t)(s.Review(owner, repo, 1, fakegithub.ReviewOptions{Author: "rev", State: fakegithub.ReviewApproved}))
	mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev"}))
	first := mustPR(t)(s.Merge(owner, repo, 1, ""))
	second := mustPR(t)(s.DeleteHeadBranch(owner, repo, 1, ""))

	seen := map[string]bool{}
	for i, e := range second.Timeline {
		if e.NodeID == "" || seen[e.NodeID] {
			t.Errorf("entry %d (%s): node id %q is empty or repeated", i, e.Kind, e.NodeID)
		}
		seen[e.NodeID] = true
		if i < len(first.Timeline) && !reflect.DeepEqual(e, first.Timeline[i]) {
			t.Errorf("entry %d changed after a later verb: %+v, was %+v", i, e, first.Timeline[i])
		}
	}
}

func TestVerbErrors(t *testing.T) {
	type S = *fakegithub.Server
	cases := []struct {
		name  string
		setup func(S)
		verb  func(S) error
		want  error
	}{
		{"unknown repo", nil, func(s S) error {
			_, err := s.OpenPR("no", "such", fakegithub.OpenPROptions{Title: "x", Head: "y"})
			return err
		}, fakegithub.ErrNotFound},
		{"unknown PR", nil, func(s S) error { _, err := s.Close(owner, repo, 99, ""); return err }, fakegithub.ErrNotFound},
		{"duplicate repo", nil, func(s S) error { _, err := s.CreateRepo(owner, repo); return err }, fakegithub.ErrConflict},
		{"duplicate open head", nil, func(s S) error {
			_, err := s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "again", Head: "feature"})
			return err
		}, fakegithub.ErrConflict},
		{"PR without a head", nil, func(s S) error {
			_, err := s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "x"})
			return err
		}, fakegithub.ErrInvalid},
		{"bad review state", nil, func(s S) error {
			_, err := s.Review(owner, repo, 1, fakegithub.ReviewOptions{Author: "rev", State: "lgtm"})
			return err
		}, fakegithub.ErrInvalid},
		{"merge twice", func(s S) { _, _ = s.Merge(owner, repo, 1, "") },
			func(s S) error { _, err := s.Merge(owner, repo, 1, ""); return err }, fakegithub.ErrConflict},
		{"reopen a merged PR", func(s S) { _, _ = s.Merge(owner, repo, 1, "") },
			func(s S) error { _, err := s.Reopen(owner, repo, 1, ""); return err }, fakegithub.ErrConflict},
		{"reopen without a head branch", func(s S) { _, _ = s.DeleteHeadBranch(owner, repo, 1, "") },
			func(s S) error { _, err := s.Reopen(owner, repo, 1, ""); return err }, fakegithub.ErrConflict},
		{"push to a closed PR", func(s S) { _, _ = s.Close(owner, repo, 1, "") },
			func(s S) error {
				_, err := s.PushCommit(owner, repo, 1, fakegithub.CommitOptions{})
				return err
			}, fakegithub.ErrConflict},
		{"close twice", func(s S) { _, _ = s.Close(owner, repo, 1, "") },
			func(s S) error { _, err := s.Close(owner, repo, 1, ""); return err }, fakegithub.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := seed(t)
			if tc.setup != nil {
				tc.setup(s)
			}
			before, now := mustPR(t)(s.GetPR(owner, repo, 1)), s.Now()
			if err := tc.verb(s); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			// A rejected verb changes nothing, the clock included.
			if after := mustPR(t)(s.GetPR(owner, repo, 1)); !reflect.DeepEqual(before, after) || !s.Now().Equal(now) {
				t.Errorf("a rejected verb changed state: %+v -> %+v", before, after)
			}
		})
	}

	t.Run("merge a draft", func(t *testing.T) {
		s := seed(t)
		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "wip", Head: "wip", Draft: true}))
		if _, err := s.Merge(owner, repo, 2, ""); !errors.Is(err, fakegithub.ErrConflict) {
			t.Fatalf("error = %v, want a conflict", err)
		}
	})
}

func TestClock(t *testing.T) {
	s := fakegithub.Start(t)
	at := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	s.SetClock(at)
	must(t)(s.CreateRepo(owner, repo))
	s.SetClock(at)
	p := mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "t", Head: "h"}))
	if !p.CreatedAt.Equal(at) || !p.UpdatedAt.Equal(at) {
		t.Errorf("created, updated = %s, %s; want %s", p.CreatedAt, p.UpdatedAt, at)
	}
	// Each verb moves the clock on one step, so the next is a second later.
	p = mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "a"}))
	if want := at.Add(time.Second); !p.UpdatedAt.Equal(want) {
		t.Errorf("updated after one step = %s, want %s", p.UpdatedAt, want)
	}
	s.SetClockStep(0)
	s.Advance(time.Hour)
	want := s.Now()
	for range 2 {
		p = mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "a"}))
	}
	if !p.UpdatedAt.Equal(want) || !s.Now().Equal(want) {
		t.Errorf("with no step: updated %s, now %s; want both %s", p.UpdatedAt, s.Now(), want)
	}
	var detail pull
	get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls/1").decode(t, &detail)
	if detail.UpdatedAt != "2030-05-06T08:08:11Z" {
		t.Errorf("API updated_at = %s", detail.UpdatedAt)
	}
}

func TestReset(t *testing.T) {
	s := seed(t)
	get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls")
	if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultServerError}); err != nil {
		t.Fatal(err)
	}
	first := mustPR(t)(s.GetPR(owner, repo, 1))

	s.Reset()

	if len(s.Requests()) != 0 || len(s.Faults()) != 0 || !s.Now().Equal(fakegithub.DefaultClock) {
		t.Errorf("after reset: %d requests, %d faults, clock %s", len(s.Requests()), len(s.Faults()), s.Now())
	}
	if resp := get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls"); resp.Status != http.StatusNotFound {
		t.Errorf("list after reset: status %d, want 404", resp.Status)
	}
	// The same verbs after a reset give the same ids and timestamps.
	must(t)(s.CreateRepo(owner, repo))
	again := mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "first", Head: "feature"}))
	if !reflect.DeepEqual(first, again) {
		t.Errorf("replay after reset differs:\n%+v\n%+v", first, again)
	}
}
