package daemon_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// TestClaudeRunRecordsAssignedSessionID: the daemon assigns a claude run its
// Session id before Start, hands the same id to the Backend (StartSpec) and to
// the launch command (`claude --session-id`), and stores it on the run row.
// StartSpec also carries the Project's primary checkout and a display label.
func TestClaudeRunRecordsAssignedSessionID(t *testing.T) {
	env := testutil.NewEnv(t)
	repo := env.NewRepo("demo")
	db, err := store.Open(filepath.Join(t.TempDir(), "logs.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, func() time.Time { return now }, nil)

	runID, err := svc.Dispatch(ctx, &store.ReserveRunInput{
		ProjectID: "demo", ProjectPath: repo, TriggerID: "daily", TriggerType: "cron",
		TaskID: "review", TaskType: "claude", ResourceKey: "cron:daily", StartedAt: now,
	}, model.TaskDef{Type: "claude", Prompt: "review the docs"})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	run := getRun(t, db, runID)
	if !uuidV4.MatchString(run.AgentSessionID) {
		t.Fatalf("agent_session_id = %q, want a version 4 UUID", run.AgentSessionID)
	}
	starts := fake.Starts()
	if len(starts) != 1 {
		t.Fatalf("want one Start, got %d", len(starts))
	}
	spec := starts[0]
	if spec.AgentSessionID != run.AgentSessionID {
		t.Fatalf("StartSpec.AgentSessionID = %q, stored %q; want the same id", spec.AgentSessionID, run.AgentSessionID)
	}
	if spec.ProjectPath != repo {
		t.Fatalf("StartSpec.ProjectPath = %q, want the primary checkout %q", spec.ProjectPath, repo)
	}
	if spec.WorkDir == repo || !strings.HasPrefix(spec.WorkDir, repo) {
		t.Fatalf("StartSpec.WorkDir = %q, want a worktree under %q", spec.WorkDir, repo)
	}
	if want := "review #" + strconv.FormatInt(runID, 10); spec.Label != want {
		t.Fatalf("StartSpec.Label = %q, want %q", spec.Label, want)
	}
	script, err := os.ReadFile(spec.LaunchScript)
	if err != nil {
		t.Fatalf("read launch script: %v", err)
	}
	if want := "claude --dangerously-skip-permissions --session-id " + run.AgentSessionID + " -p "; !strings.Contains(string(script), want) {
		t.Fatalf("launch script does not launch claude with the stored id (%q):\n%s", want, script)
	}
}

// TestBashRunHasNoSessionID: a run that launches no agent gets no Session id.
func TestBashRunHasNoSessionID(t *testing.T) {
	db := newTestStore(t)
	projectPath := t.TempDir()
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

	runID := dispatchBash(t, svc, projectPath, clk, model.TaskDef{Type: "bash", Command: "echo hi"})
	if got := getRun(t, db, runID).AgentSessionID; got != "" {
		t.Fatalf("bash run agent_session_id = %q, want empty", got)
	}
	spec := fake.Starts()[0]
	if spec.AgentSessionID != "" {
		t.Fatalf("bash StartSpec.AgentSessionID = %q, want empty", spec.AgentSessionID)
	}
	if spec.ProjectPath != projectPath || spec.WorkDir != projectPath {
		t.Fatalf("bash StartSpec paths = project %q, work %q; want both %q", spec.ProjectPath, spec.WorkDir, projectPath)
	}
}

// TestDefaultBackend: a TaskDef with no backend field runs on the Host default
// when one is set, a TaskDef's own backend field still wins, and an unknown
// default is rejected naming the registered Backends.
func TestDefaultBackend(t *testing.T) {
	db := newTestStore(t)
	projectPath := t.TempDir()
	clk := newClock()
	tmuxFake := &backendtest.Fake{}                  // registers as "tmux", the built-in default
	herdrFake := &backendtest.Fake{NameVal: "herdr"} // the Host default under test
	svc := daemon.New(db, backend.NewRegistry(tmuxFake, herdrFake), nil, clk.now, nil)
	ctx := context.Background()

	err := svc.SetDefaultBackend("zellij")
	if err == nil {
		t.Fatal("an unknown default backend must be rejected")
	}
	for _, want := range []string{`"zellij"`, "herdr, tmux"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q should contain %q", err, want)
		}
	}

	// Not set (the rejected value left it unset): the built-in default, tmux.
	in := bashReserveInput(projectPath, clk.now())
	in.ResourceKey = "unset"
	first, err := svc.Dispatch(ctx, in, model.TaskDef{Type: "bash", Command: "echo hi"})
	if err != nil {
		t.Fatalf("Dispatch with no default: %v", err)
	}
	if got := getRun(t, db, first).Backend; got != "tmux" {
		t.Fatalf("backend with no default = %q, want tmux", got)
	}

	if err := svc.SetDefaultBackend(" herdr "); err != nil {
		t.Fatalf("SetDefaultBackend(herdr): %v", err)
	}
	in = bashReserveInput(projectPath, clk.now())
	in.ResourceKey = "defaulted"
	defaulted, err := svc.Dispatch(ctx, in, model.TaskDef{Type: "bash", Command: "echo hi"})
	if err != nil {
		t.Fatalf("Dispatch with default: %v", err)
	}
	if got := getRun(t, db, defaulted).Backend; got != "herdr" {
		t.Fatalf("backend with default_backend=herdr = %q, want herdr", got)
	}
	if herdrFake.StartCount() != 1 {
		t.Fatalf("herdr starts = %d, want 1", herdrFake.StartCount())
	}

	in = bashReserveInput(projectPath, clk.now())
	in.ResourceKey = "explicit"
	explicit, err := svc.Dispatch(ctx, in, model.TaskDef{Type: "bash", Command: "echo hi", Backend: "tmux"})
	if err != nil {
		t.Fatalf("Dispatch with explicit backend: %v", err)
	}
	if got := getRun(t, db, explicit).Backend; got != "tmux" {
		t.Fatalf("a TaskDef's own backend must win over the default, got %q", got)
	}
	if herdrFake.StartCount() != 1 || tmuxFake.StartCount() != 2 {
		t.Fatalf("starts = herdr %d, tmux %d; want 1 and 2", herdrFake.StartCount(), tmuxFake.StartCount())
	}

	// Clearing the setting restores the built-in default.
	if err := svc.SetDefaultBackend(""); err != nil {
		t.Fatalf("SetDefaultBackend(empty): %v", err)
	}
	in = bashReserveInput(projectPath, clk.now())
	in.ResourceKey = "cleared"
	cleared, err := svc.Dispatch(ctx, in, model.TaskDef{Type: "bash", Command: "echo hi"})
	if err != nil {
		t.Fatalf("Dispatch after clearing: %v", err)
	}
	if got := getRun(t, db, cleared).Backend; got != "tmux" {
		t.Fatalf("backend after clearing the default = %q, want tmux", got)
	}
}

// TestAnnotateIsBestEffort: a Backend that can show run state is told when a
// run starts working and when it finishes, and an Annotate that always errors
// changes nothing about the run.
func TestAnnotateIsBestEffort(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exitCode  int
		wantState model.RunState
		wantFinal backend.DisplayState
	}{
		{"completed", 0, model.RunCompleted, backend.DisplayDone},
		{"failed", 3, model.RunFailed, backend.DisplayFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestStore(t)
			projectPath := t.TempDir()
			clk := newClock()
			fake := backendtest.New(tc.exitCode)
			fake.SetAnnotateErr(errors.New("display surface is down"))
			svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

			runID := dispatchBash(t, svc, projectPath, clk, model.TaskDef{Type: "bash", Command: "echo hi"})
			if got := getRun(t, db, runID).State; got != model.RunRunning {
				t.Fatalf("state after start = %q, want running despite the Annotate error", got)
			}
			clk.advance(time.Minute)
			if err := svc.Reap(context.Background()); err != nil {
				t.Fatalf("Reap must not surface an Annotate error: %v", err)
			}
			if got := getRun(t, db, runID).State; got != tc.wantState {
				t.Fatalf("state after reap = %q, want %q", got, tc.wantState)
			}

			notes := fake.Annotations()
			if len(notes) != 2 {
				t.Fatalf("want 2 annotations (start, finish), got %+v", notes)
			}
			binding := backend.Binding{Manager: "tmux", Target: getRun(t, db, runID).BackendTarget}
			if notes[0].State != backend.DisplayWorking || notes[0].Binding != binding {
				t.Fatalf("first annotation = %+v, want working on %+v", notes[0], binding)
			}
			if notes[1].State != tc.wantFinal || notes[1].Binding != binding || notes[1].Message == "" {
				t.Fatalf("final annotation = %+v, want %s on %+v with a message", notes[1], tc.wantFinal, binding)
			}
		})
	}
}
