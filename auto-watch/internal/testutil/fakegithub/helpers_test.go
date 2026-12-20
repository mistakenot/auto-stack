package fakegithub_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

const (
	owner = "octo"
	repo  = "demo"
)

type response struct {
	Status int
	Header http.Header
	Body   []byte
}

// do sends one request; header is alternating name, value.
func do(t testing.TB, method, url, body string, header ...string) response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response{resp.StatusCode, resp.Header, data}
}

func get(t testing.TB, url string, header ...string) response {
	t.Helper()
	return do(t, http.MethodGet, url, "", header...)
}

func (r response) decode(t testing.TB, into any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(r.Body))
	if err := dec.Decode(into); err != nil {
		t.Fatalf("decode %s: %v", r.Body, err)
	}
}

// pull is the part of the API's PR object the tests read.
type pull struct {
	Number    int     `json:"number"`
	State     string  `json:"state"`
	Draft     bool    `json:"draft"`
	Merged    bool    `json:"merged"`
	UpdatedAt string  `json:"updated_at"`
	ClosedAt  *string `json:"closed_at"`
	MergedAt  *string `json:"merged_at"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
}

// event is the part of an API timeline entry the tests read.
type event struct {
	Event  string `json:"event"`
	NodeID string `json:"node_id"`
	State  string `json:"state"`
	SHA    string `json:"sha"`
}

func listPulls(t testing.TB, s *fakegithub.Server, query string) []pull {
	t.Helper()
	resp := get(t, s.URL+"/repos/"+owner+"/"+repo+"/pulls?"+query)
	if resp.Status != http.StatusOK {
		t.Fatalf("list pulls: status %d: %s", resp.Status, resp.Body)
	}
	var out []pull
	resp.decode(t, &out)
	return out
}

func numbers(prs []pull) []int {
	out := make([]int, 0, len(prs))
	for _, p := range prs {
		out = append(out, p.Number)
	}
	return out
}

func timelineKinds(t testing.TB, s *fakegithub.Server, number string) []string {
	t.Helper()
	resp := get(t, s.URL+"/repos/"+owner+"/"+repo+"/issues/"+number+"/timeline?per_page=100")
	if resp.Status != http.StatusOK {
		t.Fatalf("timeline: status %d: %s", resp.Status, resp.Body)
	}
	var events []event
	resp.decode(t, &events)
	kinds := make([]string, 0, len(events))
	for _, e := range events {
		kind := e.Event
		if e.Event == fakegithub.KindReviewed {
			kind += ":" + e.State
		}
		kinds = append(kinds, kind)
	}
	return kinds
}

// seed starts a fake with one repo and one open PR, number 1.
func seed(t testing.TB, opts ...fakegithub.Option) *fakegithub.Server {
	t.Helper()
	s := fakegithub.Start(t, opts...)
	must(t)(s.CreateRepo(owner, repo))
	mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "first", Head: "feature"}))
	return s
}

func must(t testing.TB) func(fakegithub.Repo, error) {
	return func(_ fakegithub.Repo, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func mustPR(t testing.TB) func(fakegithub.PR, error) fakegithub.PR {
	return func(p fakegithub.PR, err error) fakegithub.PR {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
}
