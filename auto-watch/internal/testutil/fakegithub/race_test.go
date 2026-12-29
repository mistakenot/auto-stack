package fakegithub_test

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

// TestConcurrentUse hammers verbs, reads, faults and the request log at once.
// Its assertions are the invariants that must hold however the calls
// interleave; the race detector checks the rest.
func TestConcurrentUse(t *testing.T) {
	const writers, perWriter, readers = 6, 25, 6
	s := fakegithub.Start(t)
	must(t)(s.CreateRepo(owner, repo))
	base := s.URL + "/repos/" + owner + "/" + repo

	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			p, err := s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "pr", Head: fmt.Sprint("branch-", w)})
			if err != nil {
				t.Error(err)
				return
			}
			for i := range perWriter {
				switch i % 3 {
				case 0:
					_, err = s.Comment(owner, repo, p.Number, fakegithub.CommentOptions{Author: "rev"})
				case 1:
					_, err = s.PushCommit(owner, repo, p.Number, fakegithub.CommitOptions{})
				case 2:
					// Over HTTP, as the harness does it.
					resp := do(t, http.MethodPost, fmt.Sprintf("%s%s/repos/%s/%s/pulls/%d/reviews", s.URL, fakegithub.ControlPrefix, owner, repo, p.Number),
						`{"author":"rev","state":"approved"}`)
					if resp.Status != http.StatusOK {
						t.Errorf("review: status %d: %s", resp.Status, resp.Body)
					}
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	for r := range readers {
		wg.Go(func() {
			etag := ""
			for i := range 40 {
				url := base + "/pulls?state=all&sort=updated&direction=desc&per_page=3"
				if i%2 == 1 {
					url = fmt.Sprintf("%s/issues/%d/timeline", base, r%writers+1)
				}
				resp := get(t, url, "If-None-Match", etag)
				switch resp.Status {
				case http.StatusOK:
					etag = resp.Header.Get("ETag")
				case http.StatusNotModified, http.StatusNotFound, http.StatusInternalServerError:
				default:
					t.Errorf("GET %s: status %d", url, resp.Status)
				}
				_ = s.Requests()
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultServerError, Count: 1}); err != nil {
				t.Error(err)
			}
			_ = s.Faults()
			s.Advance(time.Second)
		}
	})
	wg.Wait()
	s.ClearFaults()

	// Every verb landed exactly once, with a unique id.
	seen := map[string]bool{}
	for n := 1; n <= writers; n++ {
		p := mustPR(t)(s.GetPR(owner, repo, n))
		if got, want := len(p.Timeline), 1+perWriter; got != want {
			t.Errorf("PR %d has %d timeline entries, want %d", n, got, want)
		}
		for _, e := range p.Timeline {
			if seen[e.NodeID] {
				t.Errorf("node id %s appears twice", e.NodeID)
			}
			seen[e.NodeID] = true
		}
	}
	if got := len(listPulls(t, s, "state=all&per_page=100")); got != writers {
		t.Errorf("list has %d PRs, want %d", got, writers)
	}
	recorded := s.Requests()
	if want := readers*40 + 1; len(recorded) != want {
		t.Errorf("recorded %d requests, want %d", len(recorded), want)
	}
	for i, r := range recorded {
		if r.Seq != i+1 || r.Status == 0 {
			t.Fatalf("request %d = %+v", i, r)
		}
	}
}
