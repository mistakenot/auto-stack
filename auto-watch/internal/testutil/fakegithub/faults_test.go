package fakegithub_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

func TestFaults(t *testing.T) {
	const (
		prPath   = "/repos/" + owner + "/" + repo + "/pulls/1"
		listPath = "/repos/" + owner + "/" + repo + "/pulls"
	)
	cases := []struct {
		name  string
		fault fakegithub.Fault
		check func(t *testing.T, s *fakegithub.Server, resp response)
	}{
		{"server error", fakegithub.Fault{Kind: fakegithub.FaultServerError}, func(t *testing.T, _ *fakegithub.Server, resp response) {
			if resp.Status != 500 || !strings.Contains(string(resp.Body), "Server Error") {
				t.Errorf("status %d, body %s", resp.Status, resp.Body)
			}
		}},
		{"server error with a status", fakegithub.Fault{Kind: fakegithub.FaultServerError, Status: 502}, func(t *testing.T, _ *fakegithub.Server, resp response) {
			if resp.Status != 502 {
				t.Errorf("status %d", resp.Status)
			}
		}},
		{"primary rate limit", fakegithub.Fault{Kind: fakegithub.FaultRateLimit, ResetAfter: 90 * time.Second}, func(t *testing.T, s *fakegithub.Server, resp response) {
			wantReset := strconv.FormatInt(s.Now().Add(90*time.Second).Unix(), 10)
			if resp.Status != 403 || resp.Header.Get("X-RateLimit-Remaining") != "0" || resp.Header.Get("X-RateLimit-Reset") != wantReset ||
				resp.Header.Get("Retry-After") != "" || !strings.Contains(string(resp.Body), "API rate limit exceeded") {
				t.Errorf("status %d, headers %v, body %s", resp.Status, resp.Header, resp.Body)
			}
		}},
		{"secondary rate limit", fakegithub.Fault{Kind: fakegithub.FaultSecondaryRateLimit}, func(t *testing.T, _ *fakegithub.Server, resp response) {
			if resp.Status != 403 || resp.Header.Get("Retry-After") != "60" || resp.Header.Get("X-RateLimit-Remaining") == "0" ||
				!strings.Contains(string(resp.Body), "secondary rate limit") {
				t.Errorf("status %d, headers %v, body %s", resp.Status, resp.Header, resp.Body)
			}
		}},
		{"secondary rate limit as 429", fakegithub.Fault{Kind: fakegithub.FaultSecondaryRateLimit, Status: 429, RetryAfter: 7 * time.Second}, func(t *testing.T, _ *fakegithub.Server, resp response) {
			if resp.Status != 429 || resp.Header.Get("Retry-After") != "7" {
				t.Errorf("status %d, Retry-After %q", resp.Status, resp.Header.Get("Retry-After"))
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := seed(t)
			// Armed for two requests to one route.
			tc.fault.Route, tc.fault.Count = fakegithub.RoutePullsGet, 2
			if err := s.AddFault(tc.fault); err != nil {
				t.Fatal(err)
			}
			if resp := get(t, s.URL+listPath); resp.Status != http.StatusOK {
				t.Fatalf("another route got the fault: status %d", resp.Status)
			}
			for range 2 {
				tc.check(t, s, get(t, s.URL+prPath))
			}
			if got := s.Faults(); len(got) != 0 {
				t.Errorf("faults left after the count ran out: %+v", got)
			}
			resp := get(t, s.URL+prPath)
			if resp.Status != http.StatusOK {
				t.Fatalf("after the count ran out: status %d", resp.Status)
			}
			// A faulted request uses no quota: only the list and this one did.
			if got := resp.Header.Get("X-RateLimit-Used"); got != "2" {
				t.Errorf("used = %s, want 2", got)
			}
			recorded := s.Requests()
			if recorded[1].Fault != tc.fault.Kind || recorded[2].Fault != tc.fault.Kind || recorded[0].Fault != "" || recorded[3].Fault != "" {
				t.Errorf("recorded faults = %q %q %q %q", recorded[0].Fault, recorded[1].Fault, recorded[2].Fault, recorded[3].Fault)
			}
		})
	}

	t.Run("global and until cleared", func(t *testing.T) {
		s := seed(t)
		if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultServerError}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{prPath, listPath, "/nope", prPath} {
			if resp := get(t, s.URL+path); resp.Status != 500 {
				t.Errorf("GET %s: status %d, want 500", path, resp.Status)
			}
		}
		s.ClearFaults()
		if resp := get(t, s.URL+prPath); resp.Status != http.StatusOK {
			t.Errorf("after ClearFaults: status %d", resp.Status)
		}
	})

	t.Run("hang until the client gives up", func(t *testing.T) {
		s := seed(t)
		if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultHang, Count: 1}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+prPath, nil)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("a hung request answered with status %d", resp.StatusCode)
		}
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) < 150*time.Millisecond {
			t.Errorf("error = %v after %s; want the client's own deadline", err, time.Since(start))
		}
		if r := s.Requests()[0]; r.Fault != fakegithub.FaultHang || r.Status != 0 {
			t.Errorf("recorded %+v", r)
		}
		if resp := get(t, s.URL+prPath); resp.Status != http.StatusOK {
			t.Errorf("after the hang: status %d", resp.Status)
		}
	})

	t.Run("slow", func(t *testing.T) {
		s := seed(t)
		if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultSlow, Delay: 200 * time.Millisecond, Count: 1}); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		resp := get(t, s.URL+prPath)
		if took := time.Since(start); resp.Status != http.StatusOK || took < 200*time.Millisecond {
			t.Errorf("status %d after %s; want 200 after at least 200ms", resp.Status, took)
		}
		start = time.Now()
		get(t, s.URL+prPath)
		if took := time.Since(start); took > 150*time.Millisecond {
			t.Errorf("the request after the slow one took %s", took)
		}
	})

	t.Run("stale list", func(t *testing.T) {
		s := seed(t)
		url := s.URL + listPath + "?state=all"
		// Armed with nothing older to serve, it waits.
		if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultStale, Route: fakegithub.RoutePullsList, Count: 1}); err != nil {
			t.Fatal(err)
		}
		old := get(t, url)
		if len(s.Faults()) != 1 || s.Requests()[0].Fault != "" {
			t.Fatalf("a stale fault fired with no earlier body to serve")
		}
		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "second", Head: "two"}))

		// The poll after the change still sees the old list, once. A client
		// holding the old ETag gets a 304: it cannot tell anything changed.
		stale := get(t, url)
		if !bytes.Equal(stale.Body, old.Body) || stale.Header.Get("ETag") != old.Header.Get("ETag") {
			t.Errorf("stale body = %s", stale.Body)
		}
		if r := s.Requests()[1]; r.Fault != fakegithub.FaultStale {
			t.Errorf("recorded fault %q", r.Fault)
		}
		fresh := get(t, url, "If-None-Match", old.Header.Get("ETag"))
		var prs []pull
		fresh.decode(t, &prs)
		if fresh.Status != http.StatusOK || len(prs) != 2 {
			t.Errorf("after the stale one: status %d, %d PRs; want the fresh list", fresh.Status, len(prs))
		}

		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "third", Head: "three"}))
		if err := s.AddFault(fakegithub.Fault{Kind: fakegithub.FaultStale, Count: 1}); err != nil {
			t.Fatal(err)
		}
		if resp := get(t, url, "If-None-Match", fresh.Header.Get("ETag")); resp.Status != http.StatusNotModified {
			t.Errorf("conditional GET of a stale list: status %d, want 304", resp.Status)
		}
	})

	t.Run("one fault per request, in the order added", func(t *testing.T) {
		s := seed(t)
		url := s.URL + listPath + "?state=all"
		old := get(t, url)
		mustPR(t)(s.OpenPR(owner, repo, fakegithub.OpenPROptions{Title: "second", Head: "two"}))
		for _, f := range []fakegithub.Fault{
			{Kind: fakegithub.FaultSlow, Delay: time.Millisecond, Count: 1},
			{Kind: fakegithub.FaultStale, Count: 1},
			{Kind: fakegithub.FaultServerError, Count: 1},
		} {
			if err := s.AddFault(f); err != nil {
				t.Fatal(err)
			}
		}
		slow, stale, failed, clean := get(t, url), get(t, url), get(t, url), get(t, url)
		if bytes.Equal(slow.Body, old.Body) {
			t.Errorf("the slow request also used the stale fault")
		}
		if !bytes.Equal(stale.Body, old.Body) {
			t.Errorf("the second request was not stale: %s", stale.Body)
		}
		if failed.Status != http.StatusInternalServerError || clean.Status != http.StatusOK {
			t.Errorf("statuses %d, %d; want 500 then 200", failed.Status, clean.Status)
		}
		var got []fakegithub.FaultKind
		for _, r := range s.Requests()[1:] {
			got = append(got, r.Fault)
		}
		want := []fakegithub.FaultKind{fakegithub.FaultSlow, fakegithub.FaultStale, fakegithub.FaultServerError, ""}
		if !slices.Equal(got, want) {
			t.Errorf("recorded faults %q, want %q", got, want)
		}
	})

	t.Run("invalid faults are rejected", func(t *testing.T) {
		s := seed(t)
		for _, f := range []fakegithub.Fault{
			{Kind: "explode"},
			{Kind: fakegithub.FaultServerError, Status: 404},
			{Kind: fakegithub.FaultSecondaryRateLimit, Status: 500},
			{Kind: fakegithub.FaultHang, Route: "pulls.nope"},
			{Kind: fakegithub.FaultHang, Count: -1},
		} {
			if err := s.AddFault(f); !errors.Is(err, fakegithub.ErrInvalid) {
				t.Errorf("AddFault(%+v) = %v, want ErrInvalid", f, err)
			}
		}
	})
}
