// Package backendtest provides a scriptable fake backend.Backend for tests. It
// replaces the ad-hoc per-test fakes that implemented the old tmux-shaped
// interface, and lets a test drive a run's Status (running / exited N / lost)
// and inject errors from Start, Status and Stop without needing tmux. It also
// holds the runs it started so Find and List answer like a real manager, and
// records every Annotate call (it implements the optional backend.Annotator).
package backendtest

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"

	"github.com/mistakenot/auto-shared/backend"
)

// Fake is a scriptable backend.Backend. The zero value is usable: it keeps runs
// running (it writes no exit-code file) and records Start/Stop calls. Set
// ExitCode to make Start record a completion through the shared contract (an
// exit-code file in the run dir), or Lost to make Status report a vanished run.
type Fake struct {
	// NameVal is the registry name. Empty means "tmux" so it resolves as the
	// default backend for runs that set no backend field.
	NameVal string

	mu sync.Mutex
	// exitCode, when non-nil, is written to the run's exit-code file on Start,
	// so Status reports the run exited with that code.
	exitCode *int
	// lost makes Status report StatusLost when no exit was recorded.
	lost bool
	// startErr/statusErr/stopErr are injected per-call errors.
	startErr  error
	statusErr error
	stopErr   error
	// startBinding, when set, is returned by Start together with startErr
	// (used to model ErrStartUncertain, which carries a Binding).
	startBinding *backend.Binding

	// findErr/listErr/annotateErr are injected per-call errors.
	findErr     error
	listErr     error
	annotateErr error

	starts []backend.StartSpec
	stops  []backend.Binding
	// held maps the Target of every run the fake still holds to its owner: a
	// run is held from a Start that returned a Binding until Stop, whether or
	// not its command has exited (as tmux keeps an exited session).
	held        map[string]string
	annotations []Annotation
}

// Annotation is one recorded Annotate call.
type Annotation struct {
	Binding backend.Binding
	State   backend.DisplayState
	Message string
}

var _ backend.Annotator = (*Fake)(nil)

// New returns a Fake that completes every run it starts with the given exit
// code (the common "run succeeds / fails with code N" case).
func New(exitCode int) *Fake {
	f := &Fake{}
	f.SetExit(exitCode)
	return f
}

// Name implements backend.Backend. Empty NameVal resolves to "tmux".
func (f *Fake) Name() string {
	if f.NameVal == "" {
		return backend.DefaultBackendName
	}
	return f.NameVal
}

// SetExit makes Start record a completion with the given exit code.
func (f *Fake) SetExit(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := code
	f.exitCode = &c
	f.lost = false
}

// SetRunning makes Start leave the run running (no exit-code file written).
func (f *Fake) SetRunning() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exitCode = nil
	f.lost = false
}

// SetLost makes Status report the run as lost (no exit recorded, no session).
func (f *Fake) SetLost() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exitCode = nil
	f.lost = true
}

// SetStartErr injects a confirmed Start failure.
func (f *Fake) SetStartErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startErr = err
	f.startBinding = nil
}

// SetStartUncertain injects a Start failure that returns the given binding (to
// model ErrStartUncertain, which hands the caller a Binding to keep).
func (f *Fake) SetStartUncertain(err error, b backend.Binding) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startErr = err
	bb := b
	f.startBinding = &bb
}

// SetStatusErr injects a Status error.
func (f *Fake) SetStatusErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusErr = err
}

// SetStopErr injects a Stop error.
func (f *Fake) SetStopErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopErr = err
}

// Start implements backend.Backend.
func (f *Fake) Start(_ context.Context, spec *backend.StartSpec) (backend.Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, *spec)
	if f.startErr != nil {
		if f.startBinding != nil {
			f.hold(f.startBinding.Target, spec.Owner)
			return *f.startBinding, f.startErr
		}
		return backend.Binding{}, f.startErr
	}
	f.hold(spec.Name, spec.Owner)
	if f.exitCode != nil && spec.RunDir != "" {
		path := filepath.Join(spec.RunDir, backend.ExitCodeFile)
		_ = os.WriteFile(path, []byte(strconv.Itoa(*f.exitCode)+"\n"), 0o644) //nolint:gosec // test artifact
	}
	return backend.Binding{Manager: f.Name(), Target: spec.Name}, nil
}

// Status implements backend.Backend. It checks the exit-code file first (so a
// test that writes one, or a Start that recorded one, reports exited), then the
// scripted lost/running state.
func (f *Fake) Status(_ context.Context, _ backend.Binding, runDir string) (backend.Status, error) {
	f.mu.Lock()
	lost := f.lost
	statusErr := f.statusErr
	f.mu.Unlock()
	if statusErr != nil {
		return backend.Status{}, statusErr
	}
	code, exited, err := backend.ReadExit(runDir)
	if err != nil {
		return backend.Status{}, err
	}
	if exited {
		return backend.Status{State: backend.StatusExited, ExitCode: code}, nil
	}
	if lost {
		return backend.Status{State: backend.StatusLost}, nil
	}
	return backend.Status{State: backend.StatusRunning}, nil
}

// Probe implements backend.Prober. Status never changes the fake.
func (f *Fake) Probe(ctx context.Context, binding backend.Binding, runDir string) (backend.Status, error) {
	return f.Status(ctx, binding, runDir)
}

// Stop implements backend.Backend.
func (f *Fake) Stop(_ context.Context, binding backend.Binding) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, binding)
	if f.stopErr == nil {
		delete(f.held, binding.Target)
	}
	return f.stopErr
}

// hold records a run as held. The caller holds f.mu.
func (f *Fake) hold(target, owner string) {
	if f.held == nil {
		f.held = map[string]string{}
	}
	f.held[target] = owner
}

// Find implements backend.Backend over the runs the fake holds. A fake set to
// lost holds nothing, matching Status.
func (f *Fake) Find(_ context.Context, name string) (backend.Binding, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.findErr != nil {
		return backend.Binding{}, false, f.findErr
	}
	if _, ok := f.held[name]; !ok || f.lost {
		return backend.Binding{}, false, nil
	}
	return backend.Binding{Manager: f.Name(), Target: name}, true, nil
}

// List implements backend.Backend: the held runs started with the given owner,
// sorted by Target.
func (f *Fake) List(_ context.Context, owner string) ([]backend.Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if owner == "" || f.lost {
		return nil, nil
	}
	var out []backend.Binding
	for target, o := range f.held {
		if o == owner {
			out = append(out, backend.Binding{Manager: f.Name(), Target: target})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out, nil
}

// Annotate implements backend.Annotator: it records the call and returns the
// injected error, if any.
func (f *Fake) Annotate(_ context.Context, binding backend.Binding, state backend.DisplayState, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.annotations = append(f.annotations, Annotation{Binding: binding, State: state, Message: message})
	return f.annotateErr
}

// SetFindErr injects a Find error.
func (f *Fake) SetFindErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findErr = err
}

// SetListErr injects a List error.
func (f *Fake) SetListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

// SetAnnotateErr injects an Annotate error.
func (f *Fake) SetAnnotateErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.annotateErr = err
}

// Annotations returns a copy of the recorded Annotate calls, oldest first.
func (f *Fake) Annotations() []Annotation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Annotation(nil), f.annotations...)
}

// Starts returns a copy of the recorded Start specs.
func (f *Fake) Starts() []backend.StartSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]backend.StartSpec(nil), f.starts...)
}

// StartCount returns how many times Start was called.
func (f *Fake) StartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.starts)
}

// StopCount returns how many times Stop was called.
func (f *Fake) StopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stops)
}
