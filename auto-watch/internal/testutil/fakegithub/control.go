package fakegithub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// ControlPrefix is where the HTTP control API lives. Requests under it are
// never recorded, rate limited or subject to faults.
const ControlPrefix = "/_control"

// ClockState is the body of GET and POST /_control/clock.
type ClockState struct {
	// Now fixes the clock at this time. On GET it is the current time.
	Now *time.Time `json:"now,omitempty"`
	// StepSeconds is how far the fixed clock moves after each verb.
	StepSeconds *float64 `json:"step_seconds,omitempty"`
	// AdvanceSeconds moves the fixed clock forward, after Now is applied.
	AdvanceSeconds float64 `json:"advance_seconds,omitempty"`
	// Real reports whether the clock follows the wall clock.
	Real bool `json:"real"`
}

// faultBody is a Fault with durations in the units a shell script can type.
type faultBody struct {
	Kind              FaultKind `json:"kind"`
	Route             Route     `json:"route"`
	Count             int       `json:"count"`
	Status            int       `json:"status"`
	RetryAfterSeconds float64   `json:"retry_after_seconds"`
	ResetAfterSeconds float64   `json:"reset_after_seconds"`
	DelayMS           float64   `json:"delay_ms"`
}

type actorBody struct {
	Actor string `json:"actor"`
}

type controlError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func seconds(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

// controlMux is the HTTP face of the verbs: each route decodes a JSON body
// and calls the Go method of the same name. A new verb is one more line here.
func (s *Server) controlMux() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			out, err := fn(r)
			if err != nil {
				writeControlError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	pr := func(r *http.Request) (owner, repo string, number int, err error) {
		number, err = strconv.Atoi(r.PathValue("number"))
		if err != nil {
			err = fmt.Errorf("%w: PR number %q; use a positive integer", ErrInvalid, r.PathValue("number"))
		}
		return r.PathValue("owner"), r.PathValue("repo"), number, err
	}
	ok := map[string]bool{"ok": true}
	const onPR = ControlPrefix + "/repos/{owner}/{repo}/pulls/{number}"

	handle("GET "+ControlPrefix+"/healthz", func(*http.Request) (any, error) { return ok, nil })
	handle("POST "+ControlPrefix+"/reset", func(*http.Request) (any, error) {
		s.Reset()
		return ok, nil
	})

	handle("GET "+ControlPrefix+"/clock", func(*http.Request) (any, error) { return s.clockState(), nil })
	handle("POST "+ControlPrefix+"/clock", func(r *http.Request) (any, error) {
		var body ClockState
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		if body.Now != nil {
			s.SetClock(*body.Now)
		}
		if body.StepSeconds != nil {
			s.SetClockStep(seconds(*body.StepSeconds))
		}
		if body.AdvanceSeconds != 0 {
			s.Advance(seconds(body.AdvanceSeconds))
		}
		return s.clockState(), nil
	})

	handle("GET "+ControlPrefix+"/requests", func(*http.Request) (any, error) { return s.Requests(), nil })
	handle("DELETE "+ControlPrefix+"/requests", func(*http.Request) (any, error) {
		s.ClearRequests()
		return ok, nil
	})

	handle("GET "+ControlPrefix+"/faults", func(*http.Request) (any, error) { return s.Faults(), nil })
	handle("DELETE "+ControlPrefix+"/faults", func(*http.Request) (any, error) {
		s.ClearFaults()
		return ok, nil
	})
	handle("POST "+ControlPrefix+"/faults", func(r *http.Request) (any, error) {
		var body faultBody
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		err := s.AddFault(Fault{
			Kind:       body.Kind,
			Route:      body.Route,
			Count:      body.Count,
			Status:     body.Status,
			RetryAfter: seconds(body.RetryAfterSeconds),
			ResetAfter: seconds(body.ResetAfterSeconds),
			Delay:      seconds(body.DelayMS / 1000),
		})
		return ok, err
	})
	handle("POST "+ControlPrefix+"/rate-limit", func(r *http.Request) (any, error) {
		var body struct {
			Limit int `json:"limit"`
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		if body.Limit < 0 {
			return nil, fmt.Errorf("%w: rate limit %d; use zero or more", ErrInvalid, body.Limit)
		}
		s.SetRateLimit(body.Limit)
		return ok, nil
	})

	handle("POST "+ControlPrefix+"/repos", func(r *http.Request) (any, error) {
		var body struct {
			Owner string `json:"owner"`
			Name  string `json:"name"`
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		return s.CreateRepo(body.Owner, body.Name)
	})
	handle("POST "+ControlPrefix+"/repos/{owner}/{repo}/pulls", func(r *http.Request) (any, error) {
		var body OpenPROptions
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		return s.OpenPR(r.PathValue("owner"), r.PathValue("repo"), body)
	})
	handle("GET "+onPR, func(r *http.Request) (any, error) {
		o, n, num, err := pr(r)
		if err != nil {
			return nil, err
		}
		return s.GetPR(o, n, num)
	})
	handle("POST "+onPR+"/commits", func(r *http.Request) (any, error) {
		var body CommitOptions
		o, n, num, err := pr(r)
		if err == nil {
			err = decode(r, &body)
		}
		if err != nil {
			return nil, err
		}
		return s.PushCommit(o, n, num, body)
	})
	handle("POST "+onPR+"/reviews", func(r *http.Request) (any, error) {
		var body ReviewOptions
		o, n, num, err := pr(r)
		if err == nil {
			err = decode(r, &body)
		}
		if err != nil {
			return nil, err
		}
		return s.Review(o, n, num, body)
	})
	handle("POST "+onPR+"/comments", func(r *http.Request) (any, error) {
		var body CommentOptions
		o, n, num, err := pr(r)
		if err == nil {
			err = decode(r, &body)
		}
		if err != nil {
			return nil, err
		}
		return s.Comment(o, n, num, body)
	})
	// The verbs that take only an actor.
	for path, verb := range map[string]func(owner, repo string, number int, actor string) (PR, error){
		"/merge":              s.Merge,
		"/close":              s.Close,
		"/reopen":             s.Reopen,
		"/delete-head-branch": s.DeleteHeadBranch,
	} {
		handle("POST "+onPR+path, func(r *http.Request) (any, error) {
			var body actorBody
			o, n, num, err := pr(r)
			if err == nil {
				err = decode(r, &body)
			}
			if err != nil {
				return nil, err
			}
			return verb(o, n, num, body.Actor)
		})
	}

	mux.HandleFunc(ControlPrefix+"/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": controlError{
			Code:    "unknown_control_route",
			Message: fmt.Sprintf("no control route %s %s; see the fakegithub README for the list", r.Method, r.URL.Path),
		}})
	})
	return mux
}

func (s *Server) clockState() ClockState {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.read()
	step := s.clock.step.Seconds()
	return ClockState{Now: &now, StepSeconds: &step, Real: s.clock.real}
}

// decode reads a JSON body strictly; an empty body is an empty object.
func decode(r *http.Request, into any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: request body: %w; send a JSON object with the fields in the fakegithub README", ErrInvalid, err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// The status is sent; all that is left is to say so in the body.
		fmt.Fprintf(w, `{"error":{"code":"internal","message":%q}}`, err.Error())
	}
}

func writeControlError(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, "internal"
	switch {
	case errors.Is(err, ErrNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, ErrConflict):
		status, code = http.StatusConflict, "conflict"
	case errors.Is(err, ErrInvalid):
		status, code = http.StatusBadRequest, "invalid"
	}
	writeJSON(w, status, map[string]any{"error": controlError{Code: code, Message: err.Error()}})
}
