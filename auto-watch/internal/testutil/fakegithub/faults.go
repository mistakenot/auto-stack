package fakegithub

import (
	"fmt"
	"time"
)

// FaultKind names one way the fake can misbehave.
type FaultKind string

const (
	// FaultServerError answers with Status (default 500).
	FaultServerError FaultKind = "server_error"
	// FaultRateLimit answers 403 with X-RateLimit-Remaining: 0, the primary
	// rate limit. X-RateLimit-Reset is the clock plus ResetAfter (default:
	// the end of the current rate-limit window).
	FaultRateLimit FaultKind = "rate_limit"
	// FaultSecondaryRateLimit answers Status (403 by default, or 429) with a
	// Retry-After header of RetryAfter (default 60s).
	FaultSecondaryRateLimit FaultKind = "secondary_rate_limit"
	// FaultHang holds the request open until the client gives up.
	FaultHang FaultKind = "hang"
	// FaultStale serves the body this exact request got before the state last
	// changed, with that body's ETag. It stays armed until it has such a body
	// to serve, so arm it after the change you want hidden.
	FaultStale FaultKind = "stale"
	// FaultSlow waits Delay of real time (default 1s), then answers normally.
	FaultSlow FaultKind = "slow"
)

// Fault is a fault mode armed for some requests.
type Fault struct {
	Kind FaultKind `json:"kind"`
	// Route limits the fault to one route; empty means every API request,
	// unknown routes included.
	Route Route `json:"route,omitempty"`
	// Count is how many requests the fault applies to. Zero means every
	// matching request until ClearFaults.
	Count int `json:"count,omitempty"`
	// Status overrides the status of server_error and secondary_rate_limit.
	Status int `json:"status,omitempty"`
	// RetryAfter is the Retry-After of secondary_rate_limit.
	RetryAfter time.Duration `json:"retry_after,omitempty"`
	// ResetAfter is how far ahead of the clock rate_limit puts its reset.
	ResetAfter time.Duration `json:"reset_after,omitempty"`
	// Delay is how long slow waits.
	Delay time.Duration `json:"delay,omitempty"`
}

type armedFault struct {
	Fault
	remaining int // meaningful only when Count > 0
}

// AddFault arms a fault. Faults are tried in the order they were added and at
// most one applies to a request.
func (s *Server) AddFault(f Fault) error {
	switch f.Kind {
	case FaultServerError:
		if f.Status == 0 {
			f.Status = 500
		}
		if f.Status < 500 || f.Status > 599 {
			return fmt.Errorf("%w: server_error status %d; use a 5xx status", ErrInvalid, f.Status)
		}
	case FaultSecondaryRateLimit:
		if f.Status == 0 {
			f.Status = 403
		}
		if f.Status != 403 && f.Status != 429 {
			return fmt.Errorf("%w: secondary_rate_limit status %d; use 403 or 429", ErrInvalid, f.Status)
		}
		if f.RetryAfter == 0 {
			f.RetryAfter = time.Minute
		}
	case FaultSlow:
		if f.Delay == 0 {
			f.Delay = time.Second
		}
	case FaultRateLimit, FaultHang, FaultStale:
	default:
		return fmt.Errorf("%w: fault kind %q; use server_error, rate_limit, secondary_rate_limit, hang, stale or slow", ErrInvalid, f.Kind)
	}
	if f.Count < 0 {
		return fmt.Errorf("%w: fault count %d; use 0 for every request or a positive count", ErrInvalid, f.Count)
	}
	if f.Route != RouteAny && f.Route != RouteUnknown && !knownRoute(f.Route) {
		return fmt.Errorf("%w: fault route %q; use one of %v, %q, or leave it empty for every route", ErrInvalid, f.Route, routeNames(), RouteUnknown)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &armedFault{Fault: f, remaining: f.Count})
	return nil
}

// ClearFaults disarms every fault.
func (s *Server) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = nil
}

// Faults lists the armed faults; Count is what remains of each.
func (s *Server) Faults() []Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Fault, 0, len(s.faults))
	for _, f := range s.faults {
		fault := f.Fault
		fault.Count = f.remaining
		out = append(out, fault)
	}
	return out
}

// takeFault finds the first armed fault for route, in the order added, and
// uses one of its count. Exactly one fault applies to a request. staleOK
// says whether the request has an older body to serve: a stale fault without
// one is passed over and stays armed.
func (s *Server) takeFault(route Route, staleOK func() bool) *Fault {
	for i, f := range s.faults {
		if f.Route != RouteAny && f.Route != route {
			continue
		}
		// A stale fault with nothing older to serve stays armed and lets
		// the faults after it have the request.
		if f.Kind == FaultStale && !staleOK() {
			continue
		}
		if f.Count > 0 {
			f.remaining--
			if f.remaining == 0 {
				s.faults = append(s.faults[:i:i], s.faults[i+1:]...)
			}
		}
		fault := f.Fault
		return &fault
	}
	return nil
}
