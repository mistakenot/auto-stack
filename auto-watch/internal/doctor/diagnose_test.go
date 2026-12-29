package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

var testNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// fakeSystemctl answers `systemctl show` with canned properties.
type fakeSystemctl struct {
	stdout string
	stderr string
	err    error
	calls  [][]string
}

func (f *fakeSystemctl) Run(_ context.Context, name string, args ...string) (stdout, stderr string, err error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	return f.stdout, f.stderr, f.err
}

func foundSystemctl(string) (string, error) { return "/usr/bin/systemctl", nil }

// doctorHome points HOME at a fresh dir holding a valid Host config, an empty
// project registry and the watch dirs: a Host on which every config check
// passes and no daemon has ever run.
func doctorHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := config.EnsureGlobalDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	autoDir := filepath.Join(home, ".auto")
	writeFile(t, filepath.Join(autoDir, "host.json"), `{"hostId":"dev-box.charlie"}`)
	writeFile(t, filepath.Join(autoDir, "projects.json"), `{"projects":[]}`)
	return home
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeHeartbeatFile(t *testing.T, lastOK *time.Time, lastErr string) {
	t.Helper()
	path, err := config.HeartbeatPath()
	if err != nil {
		t.Fatal(err)
	}
	hb := daemon.Heartbeat{PID: os.Getpid(), LastTickAt: testNow, LastOKTickAt: lastOK, LastError: lastErr}
	data, err := json.Marshal(hb)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
}

func writePIDFile(t *testing.T, pid int) {
	t.Helper()
	path, err := config.PIDPath()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, fmt.Sprintf(`{"pid":%d}`, pid))
}

// holdDaemonLock takes the daemon lock for the test, as a running daemon does.
func holdDaemonLock(t *testing.T) {
	t.Helper()
	path, err := config.LockPath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := daemon.AcquireLock(path)
	if err != nil {
		t.Fatalf("acquire daemon lock: %v", err)
	}
	t.Cleanup(func() { _ = lock.Release() })
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func findCheck(t *testing.T, checks []model.DoctorCheck, name string) model.DoctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("no %q check in %+v", name, checks)
	return model.DoctorCheck{}
}

// baseOptions never reaches the real systemd or the real hook port: no unit
// is installed and the hook address is a free one.
func baseOptions(t *testing.T) *Options {
	t.Helper()
	return &Options{
		CWD:       t.TempDir(),
		Backends:  []string{"tmux"},
		Now:       func() time.Time { return testNow },
		Runner:    &fakeSystemctl{},
		LookPath:  foundSystemctl,
		UnitPaths: []string{filepath.Join(t.TempDir(), "user.service"), filepath.Join(t.TempDir(), "system.service")},
		HookAddr:  freeAddr(t),
		DiskFree:  func(string) (int64, error) { return 5 << 30, nil },
	}
}

func TestCheckWatchSettingsUnknownDefaultBackend(t *testing.T) {
	doctorHome(t)
	path, err := config.SettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, `{"default_backend":"zellij"}`)

	check := checkWatchSettings([]string{"tmux", "fake"})
	if check.Status != "fail" {
		t.Fatalf("want fail, got %+v", check)
	}
	if !strings.Contains(check.Message, "unknown_backend ($.default_backend): ") {
		t.Errorf("message must carry the error path $.default_backend once, got: %s", check.Message)
	}
	if !strings.Contains(check.Message, "registered backends: fake, tmux") {
		t.Errorf("message must name the registered Backends, got: %s", check.Message)
	}
	if !strings.Contains(check.Remediation, path) || !strings.Contains(check.Remediation, "fake, tmux") {
		t.Errorf("remediation must name the file and the Backends, got: %s", check.Remediation)
	}

	// The same call `auto watch start` makes returns the same text.
	_, startErr := config.ResolveSettings([]string{"tmux", "fake"})
	if startErr == nil || startErr.Error() != check.Message+"\n"+check.Remediation {
		t.Errorf("start error and doctor check differ:\nstart:  %v\ndoctor: %s\n%s", startErr, check.Message, check.Remediation)
	}
}

func TestCheckWatchSettingsUnreadableAndValid(t *testing.T) {
	doctorHome(t)
	if check := checkWatchSettings([]string{"tmux"}); check.Status != "ok" {
		t.Fatalf("no settings file must be ok, got %+v", check)
	}
	path, _ := config.SettingsPath()
	writeFile(t, path, `{not json`)
	check := checkWatchSettings([]string{"tmux"})
	if check.Status != "fail" || !strings.Contains(check.Remediation, path) {
		t.Fatalf("an undecodable settings file must fail naming the file, got %+v", check)
	}
	writeFile(t, path, `{"default_backend":"tmux"}`)
	if check := checkWatchSettings([]string{"tmux"}); check.Status != "ok" {
		t.Fatalf("a registered default_backend must be ok, got %+v", check)
	}
}

func TestCheckHeartbeat(t *testing.T) {
	fresh := testNow.Add(-30 * time.Second)
	stale := testNow.Add(-10 * time.Minute)
	cases := []struct {
		name          string
		lastOK        *time.Time
		lastErr       string
		write         bool
		daemonRunning bool
		want          string
		wantInMessage string
	}{
		{name: "fresh", lastOK: &fresh, write: true, daemonRunning: true, want: "ok", wantInMessage: "30s ago"},
		{name: "fresh with last error", lastOK: &fresh, lastErr: "git failed", write: true, daemonRunning: true, want: "warn", wantInMessage: "git failed"},
		{name: "stale while running", lastOK: &stale, lastErr: "disk full", write: true, daemonRunning: true, want: "fail", wantInMessage: "disk full"},
		{name: "stale and not running", lastOK: &stale, write: true, want: "warn", wantInMessage: "10m0s"},
		{name: "missing while running", daemonRunning: true, want: "fail", wantInMessage: "missing"},
		{name: "missing and not running", want: "warn", wantInMessage: "missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doctorHome(t)
			if tc.write {
				writeHeartbeatFile(t, tc.lastOK, tc.lastErr)
			}
			check := checkHeartbeat(testNow, tc.daemonRunning)
			if check.Status != tc.want || !strings.Contains(check.Message, tc.wantInMessage) {
				t.Fatalf("want %s containing %q, got %+v", tc.want, tc.wantInMessage, check)
			}
		})
	}
}

func TestCheckDaemonProcess(t *testing.T) {
	// A pid that is certainly dead: beyond the kernel's pid_max ceiling.
	const deadPID = 1 << 30

	t.Run("missing pid file, no daemon", func(t *testing.T) {
		doctorHome(t)
		held, err := daemonLockHeld()
		check := checkDaemonProcess(held, err)
		if check.Status != "warn" || !strings.Contains(check.Message, "not running (no pid file)") {
			t.Fatalf("got %+v", check)
		}
	})
	t.Run("stale pid file, no daemon", func(t *testing.T) {
		doctorHome(t)
		writePIDFile(t, deadPID)
		held, err := daemonLockHeld()
		check := checkDaemonProcess(held, err)
		if check.Status != "warn" || !strings.Contains(check.Message, "which is dead") {
			t.Fatalf("got %+v", check)
		}
	})
	t.Run("running daemon", func(t *testing.T) {
		doctorHome(t)
		holdDaemonLock(t)
		writePIDFile(t, os.Getpid())
		held, err := daemonLockHeld()
		check := checkDaemonProcess(held, err)
		if check.Status != "ok" || !strings.Contains(check.Message, fmt.Sprintf("pid %d", os.Getpid())) {
			t.Fatalf("got %+v", check)
		}
	})
	t.Run("running daemon, missing pid file", func(t *testing.T) {
		doctorHome(t)
		holdDaemonLock(t)
		held, err := daemonLockHeld()
		if check := checkDaemonProcess(held, err); check.Status != "warn" {
			t.Fatalf("got %+v", check)
		}
	})
	t.Run("lock cannot be probed", func(t *testing.T) {
		if check := checkDaemonProcess(false, errors.New("permission denied")); check.Status != "unknown" {
			t.Fatalf("got %+v", check)
		}
	})
}

func TestDaemonLockHeldDoesNotCreateTheLockFile(t *testing.T) {
	doctorHome(t)
	if held, err := daemonLockHeld(); held || err != nil {
		t.Fatalf("held=%v err=%v", held, err)
	}
	path, _ := config.LockPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the doctor must not create %s (read-only), stat err=%v", path, err)
	}
}

func TestCheckDaemonService(t *testing.T) {
	userUnit := installedUnit{Path: "/home/u/.config/systemd/user/autowatch.service", User: true}
	show := func(active, sub, result string, restarts, exit int) string {
		return fmt.Sprintf("ActiveState=%s\nSubState=%s\nResult=%s\nNRestarts=%d\nExecMainStatus=%d", active, sub, result, restarts, exit)
	}
	cases := []struct {
		name   string
		unit   installedUnit
		runner *fakeSystemctl
		look   func(string) (string, error)
		want   string
		wantIn string
	}{
		{name: "no unit", unit: installedUnit{}, runner: &fakeSystemctl{}, look: foundSystemctl, want: "ok", wantIn: "no daemon unit installed"},
		{name: "no systemctl", unit: userUnit, runner: &fakeSystemctl{}, look: func(string) (string, error) { return "", errors.New("not found") }, want: "unknown", wantIn: "systemctl is not on PATH"},
		{name: "no bus", unit: userUnit, runner: &fakeSystemctl{stderr: "Failed to connect to bus: No medium found", err: errors.New("exit status 1")}, look: foundSystemctl, want: "unknown", wantIn: "Failed to connect to bus"},
		{name: "active", unit: userUnit, runner: &fakeSystemctl{stdout: show("active", "running", "success", 0, 0)}, look: foundSystemctl, want: "ok", wantIn: "active (running)"},
		{name: "restart loop", unit: userUnit, runner: &fakeSystemctl{stdout: show("activating", "auto-restart", "exit-code", 41, 1)}, look: foundSystemctl, want: "fail", wantIn: "restarts: 41; last exit status: 1"},
		{name: "failed", unit: userUnit, runner: &fakeSystemctl{stdout: show("failed", "failed", "start-limit-hit", 5, 1)}, look: foundSystemctl, want: "fail", wantIn: "start-limit-hit"},
		{name: "active after restarts", unit: userUnit, runner: &fakeSystemctl{stdout: show("active", "running", "success", 4, 0)}, look: foundSystemctl, want: "warn", wantIn: "restarts: 4"},
		{name: "inactive", unit: userUnit, runner: &fakeSystemctl{stdout: show("inactive", "dead", "success", 0, 0)}, look: foundSystemctl, want: "warn", wantIn: "inactive (dead)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := checkDaemonService(context.Background(), tc.runner, tc.look, tc.unit)
			if check.Status != tc.want || !strings.Contains(check.Message, tc.wantIn) {
				t.Fatalf("want %s containing %q, got %+v", tc.want, tc.wantIn, check)
			}
			if check.Status == "fail" && !strings.Contains(check.Remediation, "journalctl --user-unit autowatch.service") {
				t.Errorf("a failing unit must point at its journal, got: %s", check.Remediation)
			}
			if len(tc.runner.calls) == 1 {
				if got := strings.Join(tc.runner.calls[0], " "); !strings.HasPrefix(got, "systemctl --user show autowatch.service ") {
					t.Errorf("a user unit must be read with systemctl --user, got: %s", got)
				}
			}
		})
	}
}

func TestFindUnitScopeAndFlags(t *testing.T) {
	dir := t.TempDir()
	userPath := filepath.Join(dir, "user", "autowatch.service")
	systemPath := filepath.Join(dir, "system", "autowatch.service")
	if err := os.MkdirAll(filepath.Dir(systemPath), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, systemPath, "[Service]\nExecStart=/usr/bin/auto watch start --hook-addr 127.0.0.1:9000 --rpc-addr=tcp://127.0.0.1:9001\n")
	unit := findUnit([]string{userPath, systemPath}, os.ReadFile)
	if unit.Path != systemPath || unit.User {
		t.Fatalf("want the system unit, got %+v", unit)
	}
	if got := unit.flag("--hook-addr"); got != "127.0.0.1:9000" {
		t.Errorf("hook addr = %q", got)
	}
	if got := unit.flag("--rpc-addr"); got != "tcp://127.0.0.1:9001" {
		t.Errorf("rpc addr = %q", got)
	}
	if got := unit.flag("--ready-file"); got != "" {
		t.Errorf("absent flag = %q", got)
	}
}

func TestCheckListenAddrs(t *testing.T) {
	doctorHome(t)
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	busy := ln.Addr().String()

	if check := checkHookAddr(ctx, busy, false); check.Status != "fail" || !strings.Contains(check.Remediation, "--hook-addr") {
		t.Fatalf("a taken hook address with no daemon running must fail, got %+v", check)
	}
	if check := checkHookAddr(ctx, busy, true); check.Status != "ok" {
		t.Fatalf("the running daemon's own listener is not a blocker, got %+v", check)
	}
	if check := checkHookAddr(ctx, freeAddr(t), false); check.Status != "ok" {
		t.Fatalf("a free hook address must be ok, got %+v", check)
	}

	if check := checkRPCAddr(ctx, "", false); check.Status != "ok" {
		t.Fatalf("no socket yet must be ok, got %+v", check)
	}
	if check := checkRPCAddr(ctx, "tcp://"+busy, false); check.Status != "fail" {
		t.Fatalf("a served RPC address must fail, got %+v", check)
	}
	if check := checkRPCAddr(ctx, "http://nope", false); check.Status != "fail" {
		t.Fatalf("an unsupported scheme must fail, got %+v", check)
	}
	watchDir, _ := config.WatchDir()
	writeFile(t, filepath.Join(watchDir, "rpc.sock"), "not a socket")
	if check := checkRPCAddr(ctx, "", false); check.Status != "fail" || !strings.Contains(check.Message, "not a socket") {
		t.Fatalf("a non-socket file at the socket path must fail, got %+v", check)
	}
}

func TestStoreCheck(t *testing.T) {
	ctx := context.Background()
	t.Run("not created", func(t *testing.T) {
		doctorHome(t)
		db, check, reason := openStoreReadOnly(ctx)
		if db != nil || check.Status != "ok" || reason == "" {
			t.Fatalf("got db=%v check=%+v reason=%q", db, check, reason)
		}
		path, _ := config.DBPath()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("the doctor must not create the store, stat err=%v", err)
		}
	})
	t.Run("not a database", func(t *testing.T) {
		doctorHome(t)
		path, _ := config.DBPath()
		writeFile(t, path, "garbage, not sqlite")
		db, check, _ := openStoreReadOnly(ctx)
		if db != nil || check.Status != "fail" || !strings.Contains(check.Remediation, path) {
			t.Fatalf("got db=%v check=%+v", db, check)
		}
	})
	t.Run("migrated", func(t *testing.T) {
		doctorHome(t)
		seedStore(t, func(*store.Store) {})
		db, check, _ := openStoreReadOnly(ctx)
		if db == nil || check.Status != "ok" || !strings.Contains(check.Message, "schema v") {
			t.Fatalf("got db=%v check=%+v", db, check)
		}
		_ = db.Close()
	})
}

// seedStore creates and migrates the store under HOME, runs seed on it and
// closes it, leaving the file for the doctor to open read-only.
func seedStore(t *testing.T, seed func(*store.Store)) {
	t.Helper()
	path, err := config.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	seed(db)
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func reserveRun(t *testing.T, db *store.Store, taskID string, startedAt time.Time) int64 {
	t.Helper()
	id, err := db.ReserveRun(context.Background(), &store.ReserveRunInput{
		ProjectID: "demo", ProjectPath: "/repo", TriggerID: "cron", TriggerType: "cron",
		TaskID: taskID, TaskType: "bash", ResourceKey: "rk-" + taskID, StartedAt: startedAt,
	})
	if err != nil {
		t.Fatalf("reserve %s: %v", taskID, err)
	}
	return id
}

// TestDiagnoseStatsAgainstSeededStore: one running run past its deadline, one
// pending run, two failures in the last 24h with different reasons (and one
// older, which must not count), and one owed fire.
func TestDiagnoseStatsAgainstSeededStore(t *testing.T) {
	home := doctorHome(t)
	real := t.TempDir()
	writeFile(t, filepath.Join(home, ".auto", "projects.json"),
		fmt.Sprintf(`{"projects":[{"id":"good","path":%q},{"id":"gone","path":"/tmp/deleted-by-a-test-1618033988/gone"}]}`, real))
	ctx := context.Background()
	seedStore(t, func(db *store.Store) {
		running := reserveRun(t, db, "long", testNow.Add(-90*time.Minute))
		if err := db.UpdateRunStarted(ctx, running, &store.RunStartUpdate{
			SessionName: "s", Backend: "tmux", BackendTarget: "s", DeadlineAt: testNow.Add(-30 * time.Minute),
		}); err != nil {
			t.Fatalf("start: %v", err)
		}
		reserveRun(t, db, "queued", testNow.Add(-time.Minute))
		for taskID, fail := range map[string]struct {
			reason string
			at     time.Time
		}{
			"a": {"exit_nonzero", testNow.Add(-time.Hour)},
			"b": {"timed_out", testNow.Add(-2 * time.Hour)},
			"c": {"exit_nonzero", testNow.Add(-48 * time.Hour)},
		} {
			id := reserveRun(t, db, taskID, fail.at.Add(-time.Minute))
			if _, err := db.MarkRunFailedWithReason(ctx, id, nil, fail.at, "boom", fail.reason); err != nil {
				t.Fatalf("fail %s: %v", taskID, err)
			}
		}
		if err := db.UpsertOwedFire(ctx, "demo", "cron", "a", "backoff", testNow); err != nil {
			t.Fatalf("owed fire: %v", err)
		}
		// Streaks: "flaky" failed twice a minute ago (2-minute window, still
		// backing off), "stale" failed once an hour ago (window long over),
		// "broken" is quarantined.
		for _, streak := range []struct {
			taskID   string
			failures int
			at       time.Time
			after    int
		}{
			{"flaky", 2, testNow.Add(-time.Minute), 8},
			{"stale", 1, testNow.Add(-time.Hour), 8},
			{"broken", 2, testNow.Add(-30 * time.Minute), 2},
		} {
			for range streak.failures {
				id := reserveRun(t, db, streak.taskID, streak.at.Add(-time.Minute))
				if _, err := db.MarkRunTerminalWithStreak(ctx, &store.RunTerminalInput{
					RunID: id, State: model.RunFailed, CompletedAt: streak.at, ErrorMessage: "boom",
					FailureReason: "exit_nonzero", TaskFailure: true, QuarantineAfter: streak.after,
				}); err != nil {
					t.Fatalf("fail %s: %v", streak.taskID, err)
				}
			}
		}
	})

	report := Diagnose(ctx, baseOptions(t))
	stats := report.Stats
	if len(stats.Unavailable) != 0 {
		t.Fatalf("no stat should be unavailable, got %v", stats.Unavailable)
	}
	if got := stats.Backends; len(got.Registered) != 1 || got.Registered[0] != "tmux" || got.Default != "tmux" || got.DefaultSource != "builtin" {
		t.Errorf("backends = %+v", got)
	}
	if stats.Store.SchemaVersion == nil || *stats.Store.SchemaVersion < 4 || stats.Store.SizeBytes == nil || *stats.Store.SizeBytes <= 0 {
		t.Errorf("store = %+v", stats.Store)
	}
	if stats.Disk.FreeBytes == nil || *stats.Disk.FreeBytes != 5<<30 {
		t.Errorf("disk = %+v", stats.Disk)
	}
	runs := stats.Runs
	if runs == nil || runs.Active != 2 || runs.Running != 1 || runs.Pending != 1 || runs.PastDeadline != 1 ||
		runs.OldestRunningAgeSeconds == nil || *runs.OldestRunningAgeSeconds != int64((90*time.Minute).Seconds()) {
		t.Errorf("runs = %+v", runs)
	}
	failures := stats.Failures24h
	if failures == nil || failures.Total != 7 || failures.ByReason["exit_nonzero"] != 6 || failures.ByReason["timed_out"] != 1 {
		t.Errorf("failures_24h = %+v", failures)
	}
	if owed := stats.OwedFires; owed == nil || owed.Total != 1 || owed.ByReason["backoff"] != 1 {
		t.Errorf("owed_fires = %+v", owed)
	}
	if stats.Backoff.TaskDefs == nil || *stats.Backoff.TaskDefs != 1 {
		t.Errorf("backoff = %+v, want exactly the one TaskDef still inside its window", stats.Backoff)
	}
	if q := stats.Quarantined; q == nil || q.Total != 1 || len(q.TaskDefs) != 1 || q.TaskDefs[0].TaskID != "broken" ||
		q.TaskDefs[0].TaskFailures != 2 || !strings.Contains(q.TaskDefs[0].Remediation, "auto watch task unquarantine") {
		t.Errorf("quarantined = %+v, want the broken TaskDef with its remediation", q)
	}
	if projects := stats.Projects; projects == nil || projects.Registered != 2 || projects.Usable != 1 || projects.Skipped != 1 {
		t.Errorf("projects = %+v", projects)
	}

	// Stats never fail the report: the past-deadline run and the failures
	// above leave every store-derived check passing.
	if check := findCheck(t, report.Checks, "store"); check.Status != "ok" {
		t.Errorf("store check = %+v", check)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"stats"`, `"failures_24h"`, `"owed_fires"`, `"oldest_running_age_seconds"`, `"past_deadline"`, `"schema_version"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("report JSON lacks %s: %s", key, data)
		}
	}
}

// TestDiagnoseHealthyDaemon: lock held, pid file naming a live process, a
// fresh heartbeat and an active unit give ok liveness checks.
func TestDiagnoseHealthyDaemon(t *testing.T) {
	doctorHome(t)
	holdDaemonLock(t)
	writePIDFile(t, os.Getpid())
	fresh := testNow.Add(-20 * time.Second)
	writeHeartbeatFile(t, &fresh, "")
	seedStore(t, func(*store.Store) {})

	opts := baseOptions(t)
	unitDir := t.TempDir()
	unitPath := filepath.Join(unitDir, "autowatch.service")
	writeFile(t, unitPath, "[Service]\nExecStart=/usr/bin/auto watch start\n")
	opts.UnitPaths = []string{unitPath, filepath.Join(unitDir, "none.service")}
	opts.Runner = &fakeSystemctl{stdout: "ActiveState=active\nSubState=running\nResult=success\nNRestarts=0\nExecMainStatus=0"}

	report := Diagnose(context.Background(), opts)
	for _, name := range []string{"watch_settings", "watch_dir", "store", "hook_addr", "rpc_addr", "daemon_service", "daemon_process", "heartbeat"} {
		if check := findCheck(t, report.Checks, name); check.Status != "ok" {
			t.Errorf("%s = %+v, want ok", name, check)
		}
	}
}

// TestDiagnoseStartBlockedWithoutDaemon is the acceptance case: on a Host
// whose settings stop the daemon starting, the doctor says so with the fix,
// while the daemon is not running and systemd is looping on it.
func TestDiagnoseStartBlockedWithoutDaemon(t *testing.T) {
	doctorHome(t)
	settingsPath, _ := config.SettingsPath()
	writeFile(t, settingsPath, `{"default_backend":"zellij"}`)

	opts := baseOptions(t)
	unitDir := t.TempDir()
	unitPath := filepath.Join(unitDir, "autowatch.service")
	writeFile(t, unitPath, "[Service]\nExecStart=/usr/bin/auto watch start\n")
	opts.UnitPaths = []string{unitPath, filepath.Join(unitDir, "none.service")}
	opts.Runner = &fakeSystemctl{stdout: "ActiveState=activating\nSubState=auto-restart\nResult=exit-code\nNRestarts=12\nExecMainStatus=1"}

	report := Diagnose(context.Background(), opts)
	if report.Status != "fail" {
		t.Fatalf("status = %s, want fail", report.Status)
	}
	settings := findCheck(t, report.Checks, "watch_settings")
	if settings.Status != "fail" || !strings.Contains(settings.Remediation, settingsPath) {
		t.Errorf("watch_settings = %+v", settings)
	}
	if service := findCheck(t, report.Checks, "daemon_service"); service.Status != "fail" || !strings.Contains(service.Message, "restarting repeatedly") {
		t.Errorf("daemon_service = %+v", service)
	}
	if process := findCheck(t, report.Checks, "daemon_process"); process.Status != "warn" {
		t.Errorf("daemon_process = %+v", process)
	}
	if got := report.Stats.Backends; got.DefaultSource != "invalid" || got.Default != "" {
		t.Errorf("backends = %+v", got)
	}
	if report.Stats.Unavailable["store"] == "" {
		t.Errorf("with no store the stats must say so, got %+v", report.Stats.Unavailable)
	}
}

// TestCheckInstanceID: the doctor reads the store's instance id file without
// creating it. Not generated yet and well-formed are ok; malformed fails and
// names the file.
func TestCheckInstanceID(t *testing.T) {
	doctorHome(t)
	dbPath, _ := config.DBPath()
	file := store.InstanceIDPath(dbPath)

	if check := checkInstanceID(); check.Status != "ok" || !strings.Contains(check.Message, "not generated yet") {
		t.Fatalf("no file: got %+v", check)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the doctor must not create the instance id file, stat err=%v", err)
	}

	writeFile(t, file, "0123456789abcdef\n")
	if check := checkInstanceID(); check.Status != "ok" || !strings.Contains(check.Message, "0123456789abcdef") {
		t.Fatalf("valid file: got %+v", check)
	}

	writeFile(t, file, "garbage\n")
	check := checkInstanceID()
	if check.Status != "fail" || !strings.Contains(check.Message, file) || !strings.Contains(check.Remediation, file) {
		t.Fatalf("malformed file: got %+v", check)
	}
	if report := Diagnose(context.Background(), baseOptions(t)); findCheck(t, report.Checks, "instance_id").Status != "fail" || report.Status != "fail" {
		t.Fatalf("Diagnose must carry the failing instance_id check, status=%s", report.Status)
	}
}
