package fakegithub_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

// TestControlAPI drives every verb over HTTP, the way the Docker harness will.
func TestControlAPI(t *testing.T) {
	s := fakegithub.Start(t)
	ctl := s.URL + fakegithub.ControlPrefix
	prCtl := ctl + "/repos/" + owner + "/" + repo + "/pulls/1"
	post := func(url, body string, want int) response {
		t.Helper()
		resp := do(t, http.MethodPost, url, body)
		if resp.Status != want {
			t.Fatalf("POST %s: status %d, want %d: %s", url, resp.Status, want, resp.Body)
		}
		return resp
	}

	post(ctl+"/clock", `{"now":"2030-01-02T03:04:05Z","step_seconds":10}`, 200)
	post(ctl+"/repos", `{"owner":"octo","name":"demo"}`, 200)
	var opened fakegithub.PR
	post(ctl+"/repos/octo/demo/pulls", `{"title":"first","head":"feature","author":"dev"}`, 200).decode(t, &opened)
	if opened.Number != 1 || opened.Author != "dev" || opened.CreatedAt.Format("15:04:05") != "03:04:15" {
		t.Errorf("opened %+v", opened)
	}
	post(prCtl+"/commits", `{"message":"more"}`, 200)
	post(prCtl+"/reviews", `{"author":"rev","state":"changes_requested","body":"no"}`, 200)
	post(prCtl+"/comments", `{"author":"dev","body":"fixed"}`, 200)
	post(prCtl+"/reviews", `{"author":"rev","state":"approved"}`, 200)
	post(prCtl+"/close", ``, 200)
	post(prCtl+"/reopen", `{"actor":"dev"}`, 200)
	post(prCtl+"/merge", `{"actor":"rev"}`, 200)
	var final fakegithub.PR
	post(prCtl+"/delete-head-branch", `{}`, 200).decode(t, &final)

	want := []string{"committed", "committed", "reviewed:changes_requested", "commented", "reviewed:approved",
		"closed", "reopened", "merged", "closed", "head_ref_deleted"}
	if got := timelineKinds(t, s, "1"); !reflect.DeepEqual(got, want) {
		t.Errorf("timeline = %v, want %v", got, want)
	}
	if !final.Merged || final.MergedBy != "rev" || !final.HeadRefDeleted || len(final.Timeline) != len(want) {
		t.Errorf("final %+v", final)
	}
	var viaGet fakegithub.PR
	get(t, prCtl).decode(t, &viaGet)
	if !reflect.DeepEqual(viaGet, final) {
		t.Errorf("GET %s differs from the last verb's result", prCtl)
	}

	// Errors carry a code and say what to do.
	for _, tc := range []struct {
		url, body string
		status    int
		code      string
	}{
		{prCtl + "/merge", ``, 409, "conflict"},
		{ctl + "/repos/octo/demo/pulls/9/close", ``, 404, "not_found"},
		{ctl + "/repos/octo/demo/pulls/x/close", ``, 400, "invalid"},
		{prCtl + "/reviews", `{"author":"rev","state":"lgtm"}`, 400, "invalid"},
		{prCtl + "/comments", `{"writer":"unknown field"}`, 400, "invalid"},
		{ctl + "/faults", `{"kind":"explode"}`, 400, "invalid"},
		{ctl + "/nope", ``, 404, "unknown_control_route"},
	} {
		var body struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		post(tc.url, tc.body, tc.status).decode(t, &body)
		if body.Error.Code != tc.code || body.Error.Message == "" {
			t.Errorf("POST %s: error %+v, want code %s", tc.url, body.Error, tc.code)
		}
	}

	// Faults, recorded requests and the rate limit.
	post(ctl+"/faults", `{"kind":"secondary_rate_limit","route":"pulls.get","count":1,"status":429,"retry_after_seconds":5}`, 200)
	var faults []fakegithub.Fault
	get(t, ctl+"/faults").decode(t, &faults)
	if len(faults) != 1 || faults[0].Kind != fakegithub.FaultSecondaryRateLimit || faults[0].Count != 1 {
		t.Errorf("faults = %+v", faults)
	}
	s.ClearRequests()
	if resp := get(t, s.URL+"/repos/octo/demo/pulls/1"); resp.Status != 429 || resp.Header.Get("Retry-After") != "5" {
		t.Errorf("faulted GET: status %d, Retry-After %q", resp.Status, resp.Header.Get("Retry-After"))
	}
	get(t, s.URL+"/unknown")
	var recorded []fakegithub.Request
	get(t, ctl+"/requests").decode(t, &recorded)
	if len(recorded) != 2 || recorded[0].Fault != fakegithub.FaultSecondaryRateLimit || recorded[1].Route != fakegithub.RouteUnknown || recorded[1].Status != 404 {
		t.Errorf("recorded = %+v", recorded)
	}
	do(t, http.MethodDelete, ctl+"/requests", "")
	post(ctl+"/faults", `{"kind":"hang"}`, 200)
	do(t, http.MethodDelete, ctl+"/faults", "")
	post(ctl+"/rate-limit", `{"limit":1}`, 200)
	get(t, s.URL+"/repos/octo/demo/pulls/1")
	if resp := get(t, s.URL+"/repos/octo/demo/pulls/1"); resp.Status != 403 {
		t.Errorf("over a limit of 1: status %d", resp.Status)
	}

	var clock fakegithub.ClockState
	post(ctl+"/clock", `{"advance_seconds":3600}`, 200).decode(t, &clock)
	if clock.Real || clock.Now == nil || !clock.Now.Equal(s.Now()) || *clock.StepSeconds != 10 {
		t.Errorf("clock = %+v", clock)
	}

	post(ctl+"/reset", ``, 200)
	if resp := get(t, prCtl); resp.Status != 404 || !strings.Contains(string(resp.Body), "create it first") {
		t.Errorf("after reset: status %d: %s", resp.Status, resp.Body)
	}
	if len(s.Requests()) != 0 {
		t.Errorf("control requests were recorded: %+v", s.Requests())
	}
}
