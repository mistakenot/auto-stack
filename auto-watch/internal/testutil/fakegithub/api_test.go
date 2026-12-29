package fakegithub_test

import (
	"bytes"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

var linkRE = regexp.MustCompile(`<([^>]+)>; rel="([a-z]+)"`)

// links parses a Link header into rel -> URL.
func links(h http.Header) map[string]string {
	out := map[string]string{}
	for _, m := range linkRE.FindAllStringSubmatch(h.Get("Link"), -1) {
		out[m[2]] = m[1]
	}
	return out
}

func rels(h http.Header) string {
	var out []string
	for _, m := range linkRE.FindAllStringSubmatch(h.Get("Link"), -1) {
		out = append(out, m[2])
	}
	return strings.Join(out, ",")
}

func TestETag(t *testing.T) {
	const (
		prURL   = "/repos/" + owner + "/" + repo + "/pulls/1"
		openURL = "/repos/" + owner + "/" + repo + "/pulls?state=open"
		tlURL   = "/repos/" + owner + "/" + repo + "/issues/1/timeline"
	)
	comment := func(n int) func(*fakegithub.Server) {
		return func(s *fakegithub.Server) {
			mustPR(t)(s.Comment(owner, repo, n, fakegithub.CommentOptions{Author: "rev"}))
		}
	}
	cases := []struct {
		name    string
		url     string
		change  func(*fakegithub.Server)
		changes bool // whether the change alters this URL's body
	}{
		{"nothing happens", prURL, func(*fakegithub.Server) {}, false},
		{"the clock moves", prURL, func(s *fakegithub.Server) { s.Advance(time.Minute) }, false},
		{"comment on this PR", prURL, comment(1), true},
		{"comment on another PR", prURL, comment(2), false},
		{"comment moves updated_at in the list", openURL, comment(1), true},
		{"closed PR is not in the open list", openURL, comment(3), false},
		{"comment adds a timeline entry", tlURL, comment(1), true},
		{"other PR's timeline", tlURL, comment(2), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := seed(t)
			mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "second", Head: "two"}))
			mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "third", Head: "three"}))
			mustPR(t)(s.Close(owner, repo, 3, ""))

			first := get(t, s.URL+tc.url)
			etag := first.Header.Get("ETag")
			if first.Status != http.StatusOK || etag == "" {
				t.Fatalf("first GET: status %d, ETag %q", first.Status, etag)
			}
			used := first.Header.Get("X-RateLimit-Used")

			tc.change(s)

			second := get(t, s.URL+tc.url, "If-None-Match", etag)
			if !tc.changes {
				if second.Status != http.StatusNotModified || len(second.Body) != 0 || second.Header.Get("ETag") != etag {
					t.Fatalf("conditional GET: status %d, ETag %q, %d body bytes; want an empty 304 with the same ETag",
						second.Status, second.Header.Get("ETag"), len(second.Body))
				}
				if got := second.Header.Get("X-RateLimit-Used"); got != used {
					t.Errorf("a 304 used quota: used %s -> %s", used, got)
				}
				return
			}
			if second.Status != http.StatusOK || second.Header.Get("ETag") == etag || bytes.Equal(second.Body, first.Body) {
				t.Fatalf("conditional GET after a change: status %d, ETag %q (was %q); want 200 with a new body and ETag",
					second.Status, second.Header.Get("ETag"), etag)
			}
			if got, want := second.Header.Get("X-RateLimit-Used"), "2"; got != want {
				t.Errorf("used = %s, want %s", got, want)
			}
		})
	}

	t.Run("weak and listed validators match", func(t *testing.T) {
		s := seed(t)
		etag := get(t, s.URL+prURL).Header.Get("ETag")
		for _, header := range []string{"W/" + etag, `"other", ` + etag, "*"} {
			if resp := get(t, s.URL+prURL, "If-None-Match", header); resp.Status != http.StatusNotModified {
				t.Errorf("If-None-Match %s: status %d, want 304", header, resp.Status)
			}
		}
		if resp := get(t, s.URL+prURL, "If-None-Match", `"other"`); resp.Status != http.StatusOK {
			t.Errorf("If-None-Match of another body: status %d, want 200", resp.Status)
		}
	})
}

func TestListPulls(t *testing.T) {
	s := seed(t)
	for i := 2; i <= 5; i++ {
		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "pr", Head: fmt.Sprint("branch-", i)}))
	}
	mustPR(t)(s.Close(owner, repo, 4, ""))
	// Updated order, oldest first: 2, 3, 5, 4 (closed), 1 (commented last).
	mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev"}))

	cases := []struct {
		query string
		want  []int
	}{
		{"", []int{5, 3, 2, 1}}, // open, created, desc
		{"state=open", []int{5, 3, 2, 1}},
		{"state=closed", []int{4}},
		{"state=all", []int{5, 4, 3, 2, 1}},
		{"state=all&direction=asc", []int{1, 2, 3, 4, 5}},
		{"state=all&sort=updated&direction=desc", []int{1, 4, 5, 3, 2}},
		{"state=all&sort=updated&direction=asc", []int{2, 3, 5, 4, 1}},
		{"state=all&sort=updated", []int{2, 3, 5, 4, 1}}, // like GitHub: asc unless sorting by created
		{"state=bogus&sort=bogus&direction=bogus", []int{5, 3, 2, 1}},
		{"state=all&per_page=2", []int{5, 4}},
		{"state=all&per_page=2&page=3", []int{1}},
		{"state=all&per_page=2&page=9", []int{}},
		{"state=all&per_page=0&page=0", []int{5, 4, 3, 2, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			if got := numbers(listPulls(t, s, tc.query)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPagination(t *testing.T) {
	s := seed(t)
	for i := 2; i <= 5; i++ {
		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "pr", Head: fmt.Sprint("branch-", i)}))
	}
	for range 4 {
		mustPR(t)(s.Comment(owner, repo, 1, fakegithub.CommentOptions{Author: "rev"}))
	}
	cases := []struct {
		name  string
		start string
		// rels on each page while following rel="next", as on the real API.
		rels  []string
		total int
	}{
		{"pulls", "/repos/" + owner + "/" + repo + "/pulls?state=all&sort=updated&direction=desc&per_page=2",
			[]string{"next,last", "prev,next,last,first", "prev,first"}, 5},
		{"timeline", "/repos/" + owner + "/" + repo + "/issues/1/timeline?per_page=2",
			[]string{"next,last", "prev,next,last,first", "prev,first"}, 5},
		{"one page has no Link", "/repos/" + owner + "/" + repo + "/pulls?per_page=100", []string{""}, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, seen := s.URL+tc.start, 0
			for page, want := range tc.rels {
				resp := get(t, url)
				if resp.Status != http.StatusOK {
					t.Fatalf("page %d: GET %s: status %d", page+1, url, resp.Status)
				}
				var items []map[string]any
				resp.decode(t, &items)
				seen += len(items)
				if got := rels(resp.Header); got != want {
					t.Errorf("page %d: rels = %q, want %q", page+1, got, want)
				}
				l := links(resp.Header)
				if l["last"] != "" && !strings.HasSuffix(l["last"], "&page="+strconv.Itoa(len(tc.rels))) {
					t.Errorf("page %d: last = %s", page+1, l["last"])
				}
				if next := l["next"]; next != "" {
					// Like GitHub, links use the /repositories/{id} form and
					// keep the request's other parameters.
					if !strings.Contains(next, "/repositories/") || !strings.Contains(next, "per_page=2") {
						t.Errorf("page %d: next = %s", page+1, next)
					}
					url = next
				}
			}
			if seen != tc.total {
				t.Errorf("following next saw %d items, want %d", seen, tc.total)
			}
		})
	}

	t.Run("past the last page", func(t *testing.T) {
		resp := get(t, s.URL+"/repos/"+owner+"/"+repo+"/issues/1/timeline?per_page=2&page=9")
		if got := rels(resp.Header); got != "prev,last,first" || string(resp.Body) != "[]" {
			t.Errorf("rels = %q, body = %s", got, resp.Body)
		}
		if l := links(resp.Header); !strings.HasSuffix(l["prev"], "page=3") {
			t.Errorf("prev = %s, want the last page", l["prev"])
		}
	})
}

func TestNotFoundAndRecording(t *testing.T) {
	s := seed(t)
	cases := []struct {
		method, path string
		route        fakegithub.Route
		docs         string
	}{
		{"GET", "/repos/" + owner + "/" + repo + "/branches", fakegithub.RouteUnknown, "https://docs.github.com/rest"},
		{"POST", "/repos/" + owner + "/" + repo + "/pulls", fakegithub.RouteUnknown, "https://docs.github.com/rest"},
		{"GET", "/rate_limit", fakegithub.RouteUnknown, "https://docs.github.com/rest"},
		{"GET", "/repos/" + owner + "/" + repo + "/pulls/99", fakegithub.RoutePullsGet, "https://docs.github.com/rest/pulls/pulls#get-a-pull-request"},
		{"GET", "/repos/no/such/pulls", fakegithub.RoutePullsList, "https://docs.github.com/rest/pulls/pulls#list-pull-requests"},
		{"GET", "/repos/" + owner + "/" + repo + "/issues/99/timeline", fakegithub.RouteIssuesTimeline, "https://docs.github.com/rest/issues/timeline#list-timeline-events-for-an-issue"},
	}
	for _, tc := range cases {
		resp := do(t, tc.method, s.URL+tc.path+"?a=b", `{"x":1}`, "Authorization", "Bearer t")
		var body struct {
			Message          string `json:"message"`
			DocumentationURL string `json:"documentation_url"`
			Status           string `json:"status"`
		}
		resp.decode(t, &body)
		if resp.Status != http.StatusNotFound || body.Message != "Not Found" || body.Status != "404" || body.DocumentationURL != tc.docs {
			t.Errorf("%s %s: status %d, body %s", tc.method, tc.path, resp.Status, resp.Body)
		}
		if resp.Header.Get("ETag") != "" {
			t.Errorf("%s %s: a 404 carries an ETag", tc.method, tc.path)
		}
	}
	// A control request is not an API request and is not recorded.
	get(t, s.URL+fakegithub.ControlPrefix+"/healthz")

	recorded := s.Requests()
	if len(recorded) != len(cases) {
		t.Fatalf("recorded %d requests, want %d", len(recorded), len(cases))
	}
	for i, tc := range cases {
		r := recorded[i]
		if r.Seq != i+1 || r.Method != tc.method || r.Path != tc.path || r.Query != "a=b" || r.Route != tc.route ||
			r.Status != http.StatusNotFound || r.Body != `{"x":1}` || r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("request %d = %+v", i, r)
		}
	}
	s.ClearRequests()
	if len(s.Requests()) != 0 {
		t.Error("ClearRequests left requests behind")
	}
}

func TestRateLimitHeaders(t *testing.T) {
	s := seed(t, fakegithub.WithRateLimit(3))
	url := s.URL + "/repos/" + owner + "/" + repo + "/pulls/1"
	reset := strconv.FormatInt(s.Now().Add(time.Hour).Unix(), 10)
	quota := func(resp response) string {
		h := resp.Header
		return strings.Join([]string{h.Get("X-RateLimit-Limit"), h.Get("X-RateLimit-Remaining"), h.Get("X-RateLimit-Used"), h.Get("X-RateLimit-Reset")}, " ")
	}
	// A 404 uses quota like any other answer.
	for i, target := range []string{url, s.URL + "/nope", url} {
		want := []string{"3 2 1 ", "3 1 2 ", "3 0 3 "}[i] + reset
		if resp := get(t, target); resp.Status == http.StatusForbidden || quota(resp) != want {
			t.Fatalf("request %d: status %d, quota %q, want %q", i+1, resp.Status, quota(resp), want)
		}
	}
	// The quota is spent: the same 403 the rate_limit fault gives.
	resp := get(t, url)
	if resp.Status != http.StatusForbidden || quota(resp) != "3 0 3 "+reset || !strings.Contains(string(resp.Body), "API rate limit exceeded") {
		t.Fatalf("over quota: status %d, quota %q, body %s", resp.Status, quota(resp), resp.Body)
	}
	// Once the clock passes the reset a new window starts.
	s.Advance(time.Hour)
	resp = get(t, url)
	if want := "3 2 1 " + strconv.FormatInt(s.Now().Add(time.Hour).Unix(), 10); resp.Status != http.StatusOK || quota(resp) != want {
		t.Fatalf("after reset: status %d, quota %q, want %q", resp.Status, quota(resp), want)
	}
}
