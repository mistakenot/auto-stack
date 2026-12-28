package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

type invariantReport struct {
	Status string `json:"status"`
	Checks []struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	} `json:"checks"`
	Violations []struct {
		Code        string `json:"code"`
		Path        string `json:"path"`
		RunID       *int64 `json:"run_id"`
		ProjectID   string `json:"project_id"`
		TaskID      string `json:"task_id"`
		Remediation string `json:"remediation"`
	} `json:"violations"`
}

// doctorInvariants runs `auto watch doctor --invariants` with the clock at now
// and returns the parsed report and the exit code.
func doctorInvariants(t *testing.T, repo string, now time.Time) (invariantReport, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	application := app.New(&stdout, &stderr)
	application.CWD = repo
	application.Now = func() time.Time { return now }
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"doctor", "--invariants"})
	code := 0
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		code = 1
		var exitErr *cli.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.Code
		}
	}
	var report invariantReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("doctor --invariants stdout is not JSON: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	return report, code
}

// wantViolation asserts the report holds exactly one violation, of code.
func wantViolation(t *testing.T, step string, report invariantReport, code int, want string) {
	t.Helper()
	got := make([]string, 0, len(report.Violations))
	for _, v := range report.Violations {
		got = append(got, v.Code)
	}
	if code == 0 || report.Status != "violated" || len(got) != 1 || got[0] != want {
		t.Fatalf("%s: want exactly [%s] and a non-zero exit, got %v (status %s, exit %d)", step, want, got, report.Status, code)
	}
	if report.Violations[0].Remediation == "" {
		t.Fatalf("%s: violation has no remediation: %+v", step, report.Violations[0])
	}
}

// stubIdleHerdr puts a herdr on PATH that answers as the real one does with no
// server running. The orphan session check lists every registered Backend, so
// without this its result depends on whether the Host has herdr installed.
func stubIdleHerdr(env *testutil.Env) {
	env.WriteExecutable("herdr", "#!/bin/sh\n"+
		`echo '{"error":{"code":"server_not_running","message":"no server"},"id":"stub"}' >&2`+"\nexit 1\n")
}

func wantClean(t *testing.T, step string, report invariantReport, code int) {
	t.Helper()
	if code != 0 || report.Status != "ok" || len(report.Violations) != 0 {
		t.Fatalf("%s: want a clean report, got status %s exit %d violations %+v checks %+v", step, report.Status, code, report.Violations, report.Checks)
	}
}

// TestDoctorInvariantsAgainstLiveDaemon starts a real run on a private tmux
// server, checks a clean daemon reports nothing, then creates each violation
// by hand — a stray worktree, a stray run dir, a stale pending row, an
// expired worktree, an orphan session, an ended session — and checks the
// report names exactly that one each time.
func TestDoctorInvariantsAgainstLiveDaemon(t *testing.T) {
	if os.Getenv("AUTOWATCH_E2E") != "1" {
		t.Skip("set AUTOWATCH_E2E=1 to run real tmux e2e tests")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	env := testutil.NewEnv(t)
	stubIdleHerdr(env)
	env.PrivateTmux()
	env.WriteExecutable("claude", "#!/usr/bin/env bash\nexit 0\n")
	repo := env.NewRepo("demo")
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, code := env.RunCLI(repo, args...)
		if code != 0 {
			t.Fatalf("auto watch %s failed: %s", strings.Join(args, " "), stderr)
		}
		return stdout
	}
	run("init")
	run("task", "create", "--id", "hang", "--bash", "sleep 300")
	start := time.Date(2026, 7, 1, 10, 0, 0, 0, time.Local)
	run("trigger", "create", "--id", "due-now", "--cron", fmt.Sprintf("%d %d * * *", start.Minute(), start.Hour()))
	run("trigger", "add-task", "--trigger", "due-now", "--task", "hang")

	var stdout, stderr bytes.Buffer
	application := app.New(&stdout, &stderr)
	application.CWD = repo
	application.Now = func() time.Time { return start }
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"start", "--once"})
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("start --once: %v\n%s", err, stderr.String())
	}

	var runs struct {
		Runs []struct {
			ID        int64  `json:"id"`
			ProjectID string `json:"project_id"`
			State     string `json:"state"`
		}
	}
	if err := json.Unmarshal([]byte(run("run", "list")), &runs.Runs); err != nil {
		t.Fatalf("run list: %v", err)
	}
	if len(runs.Runs) != 1 || runs.Runs[0].State != "running" {
		t.Fatalf("want one running run, got %+v", runs.Runs)
	}
	projectID := runs.Runs[0].ProjectID
	sessionName := fmt.Sprintf("autowatch-run-%d--hang", runs.Runs[0].ID)
	now := start.Add(time.Minute)

	report, code := doctorInvariants(t, repo, now)
	wantClean(t, "clean daemon", report, code)

	// A stray worktree under the watch worktrees dir.
	stray := filepath.Join(config.WorktreesDir(repo), "autowatch-run-77--stray")
	if err := os.MkdirAll(stray, 0o755); err != nil {
		t.Fatal(err)
	}
	report, code = doctorInvariants(t, repo, now)
	wantViolation(t, "stray worktree", report, code, "orphan_worktree")
	if err := os.RemoveAll(stray); err != nil {
		t.Fatal(err)
	}

	// A stray run dir.
	runsDir, err := config.RunsDir()
	if err != nil {
		t.Fatal(err)
	}
	strayRunDir := filepath.Join(runsDir, "777")
	if err := os.MkdirAll(strayRunDir, 0o755); err != nil {
		t.Fatal(err)
	}
	report, code = doctorInvariants(t, repo, now)
	wantViolation(t, "stray run dir", report, code, "orphan_run_dir")
	if err := os.RemoveAll(strayRunDir); err != nil {
		t.Fatal(err)
	}

	// Rows inserted by hand, straight into the store.
	dbPath, err := config.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	withStore := func(fn func(*store.Store)) {
		t.Helper()
		db, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		fn(db)
	}
	ctx := context.Background()
	reserve := func(db *store.Store, task string, at time.Time) int64 {
		t.Helper()
		id, err := db.ReserveRun(ctx, &store.ReserveRunInput{
			ProjectID: projectID, ProjectPath: repo, TriggerID: "by-hand", TriggerType: "cron",
			TaskID: task, TaskType: "bash", ResourceKey: "by-hand:" + task, StartedAt: at,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// A stale pending row.
	var staleID int64
	withStore(func(db *store.Store) { staleID = reserve(db, "stale", now.Add(-30*time.Minute)) })
	report, code = doctorInvariants(t, repo, now)
	wantViolation(t, "stale pending row", report, code, "pending_run_stale")
	withStore(func(db *store.Store) {
		if _, err := db.MarkRunTerminal(ctx, staleID, model.RunFailed, nil, now, "by hand"); err != nil {
			t.Fatal(err)
		}
	})

	// A run that ended two days ago with its worktree still on disk.
	expired := filepath.Join(config.WorktreesDir(repo), "autowatch-run-88--expired")
	if err := os.MkdirAll(expired, 0o755); err != nil {
		t.Fatal(err)
	}
	// A clean checkout: a dirty one is kept on purpose, and one git cannot
	// read is unknown.
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = expired
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	withStore(func(db *store.Store) {
		id := reserve(db, "expired", now.Add(-50*time.Hour))
		if err := db.RecordRunIntent(ctx, id, &store.RunIntent{WorktreePath: expired, Backend: "tmux"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.MarkRunTerminal(ctx, id, model.RunCompleted, nil, now.Add(-48*time.Hour), ""); err != nil {
			t.Fatal(err)
		}
	})
	report, code = doctorInvariants(t, repo, now)
	wantViolation(t, "expired worktree", report, code, "expired_worktree")
	if err := os.RemoveAll(expired); err != nil {
		t.Fatal(err)
	}
	report, code = doctorInvariants(t, repo, now)
	wantClean(t, "after removing the hand-made objects", report, code)

	// An orphan session: tagged as this daemon's, with no run row.
	instance, ok, err := store.ReadInstanceID(dbPath)
	if err != nil || !ok {
		t.Fatalf("instance id: %v %v", ok, err)
	}
	tmux := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("tmux", args...).CombinedOutput(); err != nil {
			t.Fatalf("tmux %v: %v\n%s", args, err, out)
		}
	}
	tmux("new-session", "-d", "-s", "autowatch-run-555--ghost", "sleep 300",
		";", "set-option", "-t", "autowatch-run-555--ghost", "@auto_owner", projectID+"@"+instance)
	report, code = doctorInvariants(t, repo, now)
	wantViolation(t, "orphan session", report, code, "orphan_session")
	tmux("kill-session", "-t", "autowatch-run-555--ghost")

	// End the running run's session behind the daemon's back.
	tmux("kill-session", "-t", sessionName)
	report, code = doctorInvariants(t, repo, start.Add(5*time.Minute))
	wantViolation(t, "ended session", report, code, "running_run_session_lost")
	if report.Violations[0].RunID == nil || *report.Violations[0].RunID != runs.Runs[0].ID || report.Violations[0].TaskID != "hang" {
		t.Fatalf("ended session violation does not name the run: %+v", report.Violations[0])
	}
}
