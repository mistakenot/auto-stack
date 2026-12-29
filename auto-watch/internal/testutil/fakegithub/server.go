// Package fakegithub is an in-memory fake of the GitHub REST API for tests.
//
// It models repos, PRs and their timelines as state, changed through domain
// verbs (OpenPR, Review, Merge, ...) and read through endpoints shaped like
// the real API, with ETags, pagination, rate-limit headers and fault modes.
// The same Server backs Go tests (Start) and the cmd/fakegithub binary the
// Docker harness runs, which exposes the verbs over HTTP under /_control.
//
// See README.md for the verbs, the fault modes and how to extend it.
package fakegithub

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Route names an API endpoint, for faults and recorded requests.
type Route string

const (
	RoutePullsList      Route = "pulls.list"
	RoutePullsGet       Route = "pulls.get"
	RouteIssuesTimeline Route = "issues.timeline"
	// RouteUnknown is recorded for a request no route matches.
	RouteUnknown Route = "unknown"
	// RouteAny, on a Fault, matches every API request.
	RouteAny Route = ""
)

// DefaultRateLimit is the hourly quota, as for an authenticated user.
const DefaultRateLimit = 5000

// DefaultClock is where the fixed clock starts.
var DefaultClock = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Request is one recorded API request. Control requests are not recorded.
type Request struct {
	Seq    int         `json:"seq"`
	Method string      `json:"method"`
	Path   string      `json:"path"`
	Query  string      `json:"query"`
	Route  Route       `json:"route"`
	Header http.Header `json:"header"`
	Body   string      `json:"body,omitempty"`
	// Status is the response status; 0 while in flight or when a hang ended
	// without a response.
	Status int `json:"status"`
	// Fault is the fault that shaped the response, if any.
	Fault FaultKind `json:"fault,omitempty"`
}

// Server is the fake. Its zero value is not usable; call New or Start.
type Server struct {
	// URL is the base URL of the listener Start opened; empty after New.
	URL string

	baseURL string
	control http.Handler
	done    chan struct{}
	stop    sync.Once

	mu       sync.Mutex
	clock    clock
	idSeq    int64
	repos    map[string]*repoState
	users    map[string]*User
	faults   []*armedFault
	requests []*Request
	served   map[string]*history
	limit    int
	used     int
	window   time.Time // start of the current rate-limit window
}

// history is what one exact request was last served, and what it was served
// before that body changed. FaultStale replays from it.
type history struct {
	last, prev *served
}

type served struct {
	body []byte
	etag string
	link string
}

// Option configures a Server.
type Option func(*Server)

// WithRealClock makes the clock follow the wall clock (to the second) instead
// of starting fixed at DefaultClock. SetClock switches back to a fixed clock.
func WithRealClock() Option { return func(s *Server) { s.clock.real = true } }

// WithRateLimit sets the hourly quota.
func WithRateLimit(limit int) Option { return func(s *Server) { s.limit = limit } }

// WithBaseURL fixes the URL prefix used in response bodies and Link headers.
// By default it is derived from each request's Host header.
func WithBaseURL(u string) Option {
	return func(s *Server) { s.baseURL = strings.TrimRight(u, "/") }
}

// New returns a Server with no listener; it is an http.Handler.
func New(opts ...Option) *Server {
	s := &Server{done: make(chan struct{}), limit: DefaultRateLimit}
	s.resetLocked()
	for _, o := range opts {
		o(s)
	}
	s.control = s.controlMux()
	return s
}

// Start runs a Server on a loopback listener for the length of the test.
func Start(t testing.TB, opts ...Option) *Server {
	t.Helper()
	s := New(opts...)
	ts := httptest.NewServer(s)
	s.URL = ts.URL
	t.Cleanup(func() {
		s.Shutdown() // release hung requests, or ts.Close would wait on them
		ts.Close()
	})
	return s
}

// Shutdown releases every hung or slow request. The Server keeps answering.
func (s *Server) Shutdown() { s.stop.Do(func() { close(s.done) }) }

// Reset drops all state: repos, PRs, users, faults, recorded requests, used
// quota and ids. A fixed clock goes back to DefaultClock; options are kept.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (s *Server) resetLocked() {
	s.clock.now, s.clock.step = DefaultClock, time.Second
	s.idSeq = 1000
	s.repos = map[string]*repoState{}
	s.users = map[string]*User{}
	s.faults = nil
	s.requests = nil
	s.served = map[string]*history{}
	s.used = 0
	s.window = time.Time{}
}

// Now returns the clock's current time.
func (s *Server) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clock.read()
}

// SetClock fixes the clock at t (truncated to the second, as GitHub's
// timestamps are). The next verb happens at exactly t.
func (s *Server) SetClock(t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock.real = false
	s.clock.now = t.UTC().Truncate(time.Second)
}

// Advance moves a fixed clock forward by d.
func (s *Server) Advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock.now = s.clock.now.Add(d)
}

// SetClockStep sets how far a fixed clock moves after each verb, so that
// consecutive verbs get distinct timestamps. Default one second; zero stops it.
func (s *Server) SetClockStep(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock.step = d
}

// SetRateLimit sets the hourly quota and starts a fresh window.
func (s *Server) SetRateLimit(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = limit
	s.used = 0
	s.window = time.Time{}
}

// Requests returns the recorded API requests, oldest first.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, len(s.requests))
	for i, r := range s.requests {
		out[i] = *r
		out[i].Header = r.Header.Clone()
	}
	return out
}

// ClearRequests forgets the recorded requests.
func (s *Server) ClearRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func (s *Server) treeSHA(commit string) string {
	sum := sha1.Sum([]byte("tree:" + commit))
	return hex.EncodeToString(sum[:])
}

// apiRoute is one read (or, later, write) endpoint. To add an endpoint, add a
// row to apiRoutes and write its handler; see the README.
type apiRoute struct {
	name    Route
	method  string
	pattern string // "/repos/{owner}/{repo}/..." ; {x} matches one segment
	docs    string // documentation_url of this endpoint's errors
	handle  func(s *Server, rq *apiRequest) apiResponse
}

var apiRoutes = []apiRoute{
	{RoutePullsList, http.MethodGet, "/repos/{owner}/{repo}/pulls", "https://docs.github.com/rest/pulls/pulls#list-pull-requests", (*Server).handlePullsList},
	{RoutePullsGet, http.MethodGet, "/repos/{owner}/{repo}/pulls/{number}", "https://docs.github.com/rest/pulls/pulls#get-a-pull-request", (*Server).handlePullsGet},
	{RouteIssuesTimeline, http.MethodGet, "/repos/{owner}/{repo}/issues/{number}/timeline", "https://docs.github.com/rest/issues/timeline#list-timeline-events-for-an-issue", (*Server).handleTimeline},
}

func knownRoute(name Route) bool {
	for _, rt := range apiRoutes {
		if rt.name == name {
			return true
		}
	}
	return false
}

func routeNames() []Route {
	names := make([]Route, 0, len(apiRoutes))
	for _, rt := range apiRoutes {
		names = append(names, rt.name)
	}
	return names
}

// apiRequest is what a handler gets. It runs with s.mu held.
type apiRequest struct {
	params map[string]string
	query  map[string]string // first value of each query parameter
	raw    string            // raw query, to rebuild Link URLs from
	body   []byte
	base   string
	docs   string
}

// apiResponse is what a handler returns. body is marshalled to JSON; link is
// the Link header.
type apiResponse struct {
	status int
	body   any
	link   string
}

type apiError struct {
	Message          string `json:"message"`
	DocumentationURL string `json:"documentation_url,omitempty"`
	Status           string `json:"status,omitempty"`
}

func notFound(docs string) apiResponse {
	return apiResponse{status: http.StatusNotFound, body: apiError{Message: "Not Found", DocumentationURL: docs, Status: "404"}}
}

// ServeHTTP serves the control API under ControlPrefix and the fake GitHub
// API everywhere else.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == ControlPrefix || strings.HasPrefix(r.URL.Path, ControlPrefix+"/") {
		s.control.ServeHTTP(w, r)
		return
	}
	s.serveAPI(w, r)
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	base := s.baseURL
	if base == "" {
		base = "http://" + r.Host
	}

	s.mu.Lock()
	rt, params := s.match(r.Method, r.URL.Path)
	name := RouteUnknown
	if rt != nil {
		name = rt.name
	}
	rec := &Request{
		Seq:    len(s.requests) + 1,
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Route:  name,
		Header: r.Header.Clone(),
		Body:   string(body),
	}
	s.requests = append(s.requests, rec)
	rq := &apiRequest{
		params: params,
		query:  firstValues(r),
		raw:    r.URL.RawQuery,
		body:   body,
		base:   base,
	}
	// Exactly one fault applies to a request: the first one added that
	// matches the route and, for a stale fault, has an older body to serve.
	fault := s.takeFault(name, func() bool { return s.hasOlderBody(r, rt, rq) })
	if fault != nil {
		rec.Fault = fault.Kind
	}
	if fault == nil || (fault.Kind != FaultHang && fault.Kind != FaultSlow) {
		// No wait, so answer without letting go of the lock: the state a
		// stale fault was chosen against is the state that is rendered.
		status, header, out := s.respond(r, rt, fault, rq)
		rec.Status = status
		s.mu.Unlock()
		send(w, status, header, out)
		return
	}
	s.mu.Unlock()

	// Waiting happens outside the lock so verbs and other requests go on.
	var timer <-chan time.Time
	if fault.Kind == FaultSlow {
		timer = time.After(fault.Delay)
	}
	select {
	case <-timer:
	case <-r.Context().Done():
		return
	case <-s.done:
		// Drop the connection rather than send an empty 200.
		panic(http.ErrAbortHandler)
	}

	s.mu.Lock()
	status, header, out := s.respond(r, rt, fault, rq)
	rec.Status = status
	s.mu.Unlock()
	send(w, status, header, out)
}

func send(w http.ResponseWriter, status int, header http.Header, out []byte) {
	maps.Copy(w.Header(), header)
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

// hasOlderBody reports whether a stale fault has something to serve for this
// request: a body it was served before the state last changed.
func (s *Server) hasOlderBody(r *http.Request, rt *apiRoute, rq *apiRequest) bool {
	if rt == nil || r.Method != http.MethodGet {
		return false
	}
	hist := s.served[servedKey(r)]
	if hist == nil || hist.last == nil {
		return false
	}
	if hist.prev != nil {
		return true
	}
	probe := *rq
	probe.docs = rt.docs
	resp := rt.handle(s, &probe)
	out, err := json.Marshal(resp.body)
	return err == nil && resp.status == http.StatusOK && !bytes.Equal(hist.last.body, out)
}

func servedKey(r *http.Request) string {
	return r.Method + " " + r.URL.Path + "?" + r.URL.RawQuery
}

func firstValues(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

// match finds the route for a request. Like GitHub it also accepts
// /repositories/{id}/..., the form real Link headers use.
func (s *Server) match(method, path string) (*apiRoute, map[string]string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) >= 2 && segs[0] == "repositories" {
		id, _ := strconv.ParseInt(segs[1], 10, 64)
		for _, r := range s.repos {
			if r.ID == id {
				segs = append([]string{"repos", r.Owner, r.Name}, segs[2:]...)
				break
			}
		}
	}
	for i := range apiRoutes {
		rt := &apiRoutes[i]
		want := strings.Split(strings.Trim(rt.pattern, "/"), "/")
		if rt.method != method || len(want) != len(segs) {
			continue
		}
		params := map[string]string{}
		ok := true
		for j, w := range want {
			if strings.HasPrefix(w, "{") {
				params[strings.Trim(w, "{}")] = segs[j]
			} else if w != segs[j] {
				ok = false
				break
			}
		}
		if ok {
			return rt, params
		}
	}
	return nil, nil
}

// respond builds the whole response under the lock: faults, the rate limit,
// the handler, then ETag and conditional handling.
func (s *Server) respond(r *http.Request, rt *apiRoute, fault *Fault, rq *apiRequest) (int, http.Header, []byte) {
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-GitHub-Media-Type", "github.v3; format=json")

	now := s.clock.read()
	if s.window.IsZero() || !now.Before(s.window.Add(time.Hour)) {
		s.window, s.used = now, 0
	}
	reset := s.window.Add(time.Hour)
	quota := func(used int, reset time.Time) {
		h.Set("X-RateLimit-Limit", strconv.Itoa(s.limit))
		h.Set("X-RateLimit-Remaining", strconv.Itoa(max(s.limit-used, 0)))
		h.Set("X-RateLimit-Used", strconv.Itoa(used))
		h.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		h.Set("X-RateLimit-Resource", "core")
	}
	fail := func(status int, message, docs string) (int, http.Header, []byte) {
		out, err := json.Marshal(apiError{Message: message, DocumentationURL: docs, Status: strconv.Itoa(status)})
		if err != nil {
			out = []byte(`{"message":"fakegithub: cannot encode the error"}`)
		}
		return status, h, out
	}
	const primary = "https://docs.github.com/rest/overview/resources-in-the-rest-api#rate-limiting"

	if fault != nil {
		switch fault.Kind {
		case FaultServerError:
			quota(s.used, reset)
			return fail(fault.Status, "Server Error", "")
		case FaultRateLimit:
			if fault.ResetAfter > 0 {
				reset = now.Add(fault.ResetAfter)
			}
			quota(s.limit, reset)
			return fail(http.StatusForbidden, "API rate limit exceeded for user ID 1.", primary)
		case FaultSecondaryRateLimit:
			quota(s.used, reset)
			h.Set("Retry-After", strconv.Itoa(int(fault.RetryAfter/time.Second)))
			return fail(fault.Status, "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.",
				"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits")
		}
	}
	// The quota running out for real looks exactly like the fault.
	if s.used >= s.limit {
		quota(s.used, reset)
		return fail(http.StatusForbidden, "API rate limit exceeded for user ID 1.", primary)
	}

	resp := notFound("https://docs.github.com/rest")
	if rt != nil {
		rq.docs = rt.docs
		resp = rt.handle(s, rq)
	}
	out, err := json.Marshal(resp.body)
	if err != nil {
		quota(s.used, reset)
		return fail(http.StatusInternalServerError, "fakegithub: "+err.Error(), "")
	}
	if resp.status != http.StatusOK || r.Method != http.MethodGet {
		s.used++
		quota(s.used, reset)
		return resp.status, h, out
	}

	// A cacheable read: remember what was served, replay it for FaultStale,
	// and answer 304 when the client already has it.
	sum := sha256.Sum256(out)
	fresh := &served{body: out, etag: `"` + hex.EncodeToString(sum[:]) + `"`, link: resp.link}
	key := servedKey(r)
	hist := s.served[key]
	if hist == nil {
		hist = &history{}
		s.served[key] = hist
	}
	if hist.last != nil && !bytes.Equal(hist.last.body, fresh.body) {
		hist.prev, hist.last = hist.last, fresh
	} else if hist.last == nil {
		hist.last = fresh
	}
	send := fresh
	if fault != nil && fault.Kind == FaultStale && hist.prev != nil {
		send = hist.prev
	}
	h.Set("ETag", send.etag)
	if send.link != "" {
		h.Set("Link", send.link)
	}
	if etagMatches(r.Header.Get("If-None-Match"), send.etag) {
		// Like GitHub, a 304 does not use quota.
		quota(s.used, reset)
		return http.StatusNotModified, h, nil
	}
	s.used++
	quota(s.used, reset)
	return http.StatusOK, h, send.body
}

func etagMatches(header, etag string) bool {
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			return true
		}
	}
	return false
}

func (s *Server) handlePullsList(rq *apiRequest) apiResponse {
	r, ok := s.repos[repoKey(rq.params["owner"], rq.params["repo"])]
	if !ok {
		return notFound(rq.docs)
	}
	// Like GitHub, unknown parameter values fall back to the defaults.
	state := rq.query["state"]
	if state != StateClosed && state != "all" {
		state = StateOpen
	}
	sortBy := rq.query["sort"]
	desc := sortBy != "updated" // default: created desc, anything else asc
	switch rq.query["direction"] {
	case "asc":
		desc = false
	case "desc":
		desc = true
	}
	var prs []*PR
	for _, p := range r.prs {
		if state == "all" || p.State == state {
			prs = append(prs, p)
		}
	}
	sort.Slice(prs, func(i, j int) bool {
		a, b := prs[i], prs[j]
		ta, tb := a.CreatedAt, b.CreatedAt
		if sortBy == "updated" {
			ta, tb = a.UpdatedAt, b.UpdatedAt
		}
		if desc {
			a, b, ta, tb = b, a, tb, ta
		}
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return a.Number < b.Number
	})
	rn := renderer{s: s, base: rq.base, repo: r}
	page, link := paginate(rq, fmt.Sprintf("%s/repositories/%d/pulls", rq.base, r.ID), len(prs))
	out := make([]apiPull, 0, page.end-page.start)
	for _, p := range prs[page.start:page.end] {
		out = append(out, rn.pull(p))
	}
	return apiResponse{status: http.StatusOK, body: out, link: link}
}

func (s *Server) lookup(rq *apiRequest) (*repoState, *PR) {
	r, ok := s.repos[repoKey(rq.params["owner"], rq.params["repo"])]
	if !ok {
		return nil, nil
	}
	n, _ := strconv.Atoi(rq.params["number"])
	return r, r.prs[n]
}

func (s *Server) handlePullsGet(rq *apiRequest) apiResponse {
	r, p := s.lookup(rq)
	if p == nil {
		return notFound(rq.docs)
	}
	return apiResponse{status: http.StatusOK, body: renderer{s: s, base: rq.base, repo: r}.pullDetail(p)}
}

func (s *Server) handleTimeline(rq *apiRequest) apiResponse {
	r, p := s.lookup(rq)
	if p == nil {
		return notFound(rq.docs)
	}
	rn := renderer{s: s, base: rq.base, repo: r}
	page, link := paginate(rq, fmt.Sprintf("%s/repositories/%d/issues/%d/timeline", rq.base, r.ID, p.Number), len(p.Timeline))
	out := make([]any, 0, page.end-page.start)
	for i := page.start; i < page.end; i++ {
		out = append(out, rn.entry(p, &p.Timeline[i]))
	}
	return apiResponse{status: http.StatusOK, body: out, link: link}
}

type pageRange struct{ start, end int }

// paginate applies per_page and page to total items and builds the Link
// header the way GitHub does: the request's own parameters with page
// replaced, and only the relations that exist.
func paginate(rq *apiRequest, url string, total int) (pageRange, string) {
	perPage, _ := strconv.Atoi(rq.query["per_page"])
	if perPage <= 0 {
		perPage = 30
	}
	perPage = min(perPage, 100)
	page, _ := strconv.Atoi(rq.query["page"])
	page = max(page, 1)
	last := max((total+perPage-1)/perPage, 1)

	start := min((page-1)*perPage, total)
	end := min(start+perPage, total)

	var kept []string
	for pair := range strings.SplitSeq(rq.raw, "&") {
		if pair != "" && pair != "page" && !strings.HasPrefix(pair, "page=") {
			kept = append(kept, pair)
		}
	}
	rel := func(n int, name string) string {
		return fmt.Sprintf(`<%s?%s>; rel=%q`, url, strings.Join(append(kept[:len(kept):len(kept)], "page="+strconv.Itoa(n)), "&"), name)
	}
	var links []string
	if page > 1 {
		links = append(links, rel(min(page-1, last), "prev"))
	}
	if page < last {
		links = append(links, rel(page+1, "next"))
	}
	if last > 1 {
		if page != last {
			links = append(links, rel(last, "last"))
		}
		if page > 1 {
			links = append(links, rel(1, "first"))
		}
	}
	if last == 1 {
		links = nil
	}
	return pageRange{start, end}, strings.Join(links, ", ")
}
