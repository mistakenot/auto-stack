package fakegithub_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

// subsetPaths are objects the fake deliberately renders only part of: the
// repository object has about 80 fields and the fake models a handful.
var subsetPaths = map[string]bool{".head.repo": true, ".base.repo": true}

// shapeDiff lists where the fake's JSON differs in shape from the real API's:
// a field only one side has, or a field whose JSON type differs. A null on
// either side matches anything, since the real API nulls fields freely.
func shapeDiff(path string, fake, real any) []string {
	if fake == nil || real == nil {
		return nil
	}
	switch f := fake.(type) {
	case map[string]any:
		r, ok := real.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: fake has an object, real has %T", path, real)}
		}
		var out []string
		for k, fv := range f {
			rv, ok := r[k]
			if !ok {
				out = append(out, fmt.Sprintf("%s.%s: only in the fake", path, k))
				continue
			}
			out = append(out, shapeDiff(path+"."+k, fv, rv)...)
		}
		if !subsetPaths[path] {
			for k := range r {
				if _, ok := f[k]; !ok {
					out = append(out, fmt.Sprintf("%s.%s: missing from the fake", path, k))
				}
			}
		}
		sort.Strings(out)
		return out
	case []any:
		r, ok := real.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s: fake has an array, real has %T", path, real)}
		}
		if len(f) == 0 || len(r) == 0 {
			return nil
		}
		return shapeDiff(path+"[]", f[0], r[0])
	}
	if fmt.Sprintf("%T", fake) != fmt.Sprintf("%T", real) {
		return []string{fmt.Sprintf("%s: fake has %T, real has %T", path, fake, real)}
	}
	return nil
}

// shapes are the three read endpoints' bodies, decoded.
type shapes struct {
	list     []any
	pull     any
	timeline map[string]any // one entry per event kind
}

func byKind(entries []any) map[string]any {
	out := map[string]any{}
	for _, e := range entries {
		if m, ok := e.(map[string]any); ok {
			if kind, _ := m["event"].(string); out[kind] == nil {
				out[kind] = m
			}
		}
	}
	return out
}

// fakeShapes plays every verb on one PR and reads it back.
func fakeShapes(t *testing.T) shapes {
	t.Helper()
	s := seed(t)
	mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev", Body: "hi"}))
	mustPR(t)(s.Review(owner, repo, 1, fakegithub.ReviewOptions{Author: "rev", State: fakegithub.ReviewCommented, Body: "hm"}))
	mustPR(t)(s.Close(owner, repo, 1, ""))
	mustPR(t)(s.Reopen(owner, repo, 1, ""))
	mustPR(t)(s.Merge(owner, repo, 1, ""))
	mustPR(t)(s.DeleteHeadBranch(owner, repo, 1, ""))

	var out shapes
	var timeline []any
	base := s.URL + "/repos/" + owner + "/" + repo
	get(t, base+"/pulls?state=all").decode(t, &out.list)
	get(t, base+"/pulls/1").decode(t, &out.pull)
	get(t, base+"/issues/1/timeline").decode(t, &timeline)
	out.timeline = byKind(timeline)
	return out
}

func compareShapes(t *testing.T, fake, real shapes) {
	t.Helper()
	report := func(what string, diffs []string) {
		if len(diffs) > 0 {
			t.Errorf("%s differs from the real API:\n  %s", what, strings.Join(diffs, "\n  "))
		}
	}
	if len(real.list) == 0 {
		t.Fatal("the real list is empty; nothing to compare")
	}
	report("pulls list element", shapeDiff("", fake.list[0], real.list[0]))
	report("pull", shapeDiff("", fake.pull, real.pull))
	for kind, entry := range fake.timeline {
		realEntry, ok := real.timeline[kind]
		if !ok {
			t.Logf("timeline kind %s: no real entry to compare with", kind)
			continue
		}
		report("timeline "+kind, shapeDiff("", entry, realEntry))
	}
}

// TestShapeMatchesRecordedResponses compares the fake's field names and types
// with responses recorded from the real API (testdata/, scrubbed).
func TestShapeMatchesRecordedResponses(t *testing.T) {
	load := func(name string, into any) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, into); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var real shapes
	var timeline []any
	load("pulls_list.json", &real.list)
	load("pull.json", &real.pull)
	load("timeline.json", &timeline)
	real.timeline = byKind(timeline)

	fake := fakeShapes(t)
	compareShapes(t, fake, real)
	for _, kind := range []string{"committed", "commented", "reviewed", "merged", "closed", "head_ref_deleted"} {
		if fake.timeline[kind] == nil || real.timeline[kind] == nil {
			t.Errorf("timeline kind %s was not compared", kind)
		}
	}
}

// TestContractWithLiveAPI compares the fake with the live API. It only ever
// sends GET requests. Skipped unless AUTOWATCH_GITHUB_CONTRACT=1; see the
// README for the other variables.
func TestContractWithLiveAPI(t *testing.T) {
	if os.Getenv("AUTOWATCH_GITHUB_CONTRACT") != "1" {
		t.Skip("set AUTOWATCH_GITHUB_CONTRACT=1 to compare the fake with the live GitHub API (read-only)")
	}
	env := func(name, fallback string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return fallback
	}
	target := env("AUTOWATCH_GITHUB_CONTRACT_REPO", "mistakenot/auto-stack")
	number := env("AUTOWATCH_GITHUB_CONTRACT_PR", "168")
	token := env("GH_TOKEN", os.Getenv("GITHUB_TOKEN"))
	base := "https://api.github.com/repos/" + target

	live := func(url string, into any) http.Header {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s; set GH_TOKEN if the repo is private or the anonymous quota is spent", url, resp.StatusCode, data)
		}
		if err := json.Unmarshal(data, into); err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		return resp.Header
	}
	var real shapes
	var timeline []any
	listHeader := live(base+"/pulls?state=all&sort=updated&direction=desc&per_page=2", &real.list)
	live(base+"/pulls/"+number, &real.pull)
	live(base+"/issues/"+number+"/timeline?per_page=100", &timeline)
	real.timeline = byKind(timeline)

	compareShapes(t, fakeShapes(t), real)

	// The response headers a poller relies on exist on both sides.
	s := seed(t)
	mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "second", Head: "two"}))
	mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "third", Head: "three"}))
	fakeHeader := get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls?state=all&sort=updated&direction=desc&per_page=2").Header
	for _, name := range []string{"ETag", "Link", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Used", "X-RateLimit-Reset", "X-RateLimit-Resource"} {
		if fakeHeader.Get(name) == "" || listHeader.Get(name) == "" {
			t.Errorf("header %s: fake %q, live %q", name, fakeHeader.Get(name), listHeader.Get(name))
		}
	}
	if fake, real := rels(fakeHeader), rels(listHeader); fake != real {
		t.Errorf("Link relations on page 1: fake %q, live %q", fake, real)
	}
}
