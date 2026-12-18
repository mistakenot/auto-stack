package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-shared/rpc/conformance"
	"github.com/mistakenot/auto-shared/transport"
	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
	watchconfig "github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/rpcmethods"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// setupDaemonEnv creates a test environment with all doctor prerequisites
// satisfied (tmux stub, claude stub, host.json, projects.json via init).
func setupDaemonEnv(t *testing.T) (*testutil.Env, string) {
	t.Helper()
	env := testutil.NewEnv(t)

	// Stub tmux (doctor requires >= 3.0).
	env.WriteExecutable("tmux", "#!/bin/sh\necho 'tmux 3.4'\n")

	// Stub claude (doctor requires it on PATH).
	env.WriteExecutable("claude", "#!/bin/sh\nexit 0\n")

	// Create a repo and init the project to satisfy settings + host_config + project_config checks.
	repoRoot := env.NewRepo("test")
	env.AddRemote(repoRoot, "git@github.com:test/test.git")

	_, stderr, code := env.RunCLI(repoRoot, "init", "--project-id", "test")
	if code != 0 {
		t.Fatalf("init failed (code %d): %s", code, stderr)
	}

	return env, repoRoot
}

func TestStartReadyFileAndPIDMetadata(t *testing.T) {
	_, repoRoot := setupDaemonEnv(t)

	readyPath := filepath.Join(t.TempDir(), "ready.json")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		var out, errOut bytes.Buffer
		application := app.New(&out, &errOut)
		application.CWD = repoRoot
		rootCmd := cli.NewRootCmd(application)
		rootCmd.SetArgs([]string{
			"start",
			"--rpc-addr", "tcp://127.0.0.1:0",
			"--hook-addr", "127.0.0.1:0",
			"--ready-file", readyPath,
		})
		errCh <- rootCmd.ExecuteContext(ctx)
	}()

	// Wait for the ready-file to appear.
	deadline := time.After(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("ready-file not written within timeout")
		case err := <-errCh:
			t.Fatalf("start exited early: %v", err)
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}

	// Read and verify ready-file contents (AC-7).
	data, err := os.ReadFile(readyPath)
	if err != nil {
		t.Fatal(err)
	}
	var ready map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(data), &ready); err != nil {
		t.Fatalf("parse ready-file: %v, data: %s", err, data)
	}
	if ready["addr"] == "" {
		t.Fatal("missing addr in ready-file")
	}
	if ready["hookAddr"] == "" {
		t.Fatal("missing hookAddr in ready-file")
	}

	// Verify daemon.pid.json includes rpcAddr and hookAddr (AC-7).
	home := os.Getenv("HOME")
	pidPath := filepath.Join(home, ".auto", "watch", "daemon.pid.json")
	pidData, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("read daemon.pid.json: %v", err)
	}
	var pidMeta map[string]any
	if err := json.Unmarshal(pidData, &pidMeta); err != nil {
		t.Fatalf("parse daemon.pid.json: %v", err)
	}
	if pidMeta["rpcAddr"] == nil || pidMeta["rpcAddr"].(string) == "" {
		t.Fatal("missing rpcAddr in daemon.pid.json")
	}
	if pidMeta["hookAddr"] == nil || pidMeta["hookAddr"].(string) == "" {
		t.Fatal("missing hookAddr in daemon.pid.json")
	}

	// Verify daemon.status via RPC (AC-2 via ops wiring).
	conn, dialErr := transport.Dial(ctx, "tcp://"+ready["addr"])
	if dialErr != nil {
		t.Fatalf("dial RPC: %v", dialErr)
	}
	client := conformance.NewPeerClient(conn)
	go func() { _ = client.Peer().Serve(ctx) }()

	result, callErr := client.Call(ctx, "daemon.status", nil)
	if callErr != nil {
		t.Fatalf("daemon.status call: %v", callErr)
	}
	var status rpcmethods.StatusResult
	if err := json.Unmarshal(result, &status); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if status.HostID == "" {
		t.Fatal("empty hostId in daemon.status response")
	}
	if status.Version == "" {
		t.Fatal("empty version in daemon.status response")
	}
	if status.PID == 0 {
		t.Fatal("zero pid in daemon.status response")
	}

	// Cancel and wait for clean exit.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			var exitErr *cli.ExitError
			if !(errors.As(err, &exitErr) && (exitErr.Err == nil || exitErr.Err.Error() == "")) {
				t.Fatalf("start returned error: %v", err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start didn't exit after cancel")
	}
}

// TestStartPreflightRunsDespiteBadProjectAndMissingTools (AC-5): `start` from a
// cwd whose Project has an unknown Backend, with tmux and claude missing from
// PATH, while a second registered Project has a valid bash TaskDef on a `fake`
// Backend — the daemon starts (preflight prints warnings, exits only on fatal
// checks) and runs the valid Project's TaskDef to completion.
func TestStartPreflightRunsDespiteBadProjectAndMissingTools(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".auto"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Valid host config so the fatal host_config preflight check passes.
	if _, _, _, err := watchconfig.EnsureHostFile(); err != nil {
		t.Fatalf("ensure host file: %v", err)
	}

	// Project A (the cwd): a git repo whose config declares an unknown backend —
	// an invalid-config warning, never fatal.
	repoA := filepath.Join(t.TempDir(), "proja")
	initGitRepoAt(t, gitPath, repoA)
	writeTestFile(t, filepath.Join(repoA, ".auto", "watch", "project.json"),
		`{"id":"proja","tasks":{"bad":{"type":"bash","command":"echo","backend":"herdr"}},"triggers":{}}`)

	// Project B: a valid bash TaskDef on the fake backend, fired every minute.
	dirB := filepath.Join(t.TempDir(), "projb")
	writeTestFile(t, filepath.Join(dirB, ".auto", "watch", "project.json"),
		`{"id":"projectb","tasks":{"run-b":{"type":"bash","command":"echo ok","backend":"fake"}},`+
			`"triggers":{"m":{"type":"cron","when":"* * * * *","tasks":["run-b"]}}}`)

	regPath, err := watchconfig.ProjectsPath()
	if err != nil {
		t.Fatalf("projects path: %v", err)
	}
	writeTestFile(t, regPath, fmt.Sprintf(`{"projects":[{"id":"proja","path":%q},{"id":"projectb","path":%q}]}`, repoA, dirB))

	// Make tmux and claude missing: restrict PATH to a dir with only git.
	binDir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	// Registry: the real tmux backend (never used here) plus a fake named "fake".
	fakeB := backendtest.New(0)
	fakeB.NameVal = "fake"

	var out, errOut bytes.Buffer
	application := app.New(&out, &errOut)
	application.CWD = repoA
	application.Backends = backend.NewRegistry(&backend.Tmux{}, fakeB)

	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"start", "--once"})
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("start --once must not fail on a bad Project + missing tmux/claude: %v\nstderr: %s", err, errOut.String())
	}

	// The preflight warnings were printed (tmux missing), not fatal.
	if !strings.Contains(errOut.String(), "tmux") {
		t.Fatalf("expected a tmux warning on stderr, got: %s", errOut.String())
	}

	// The valid Project B's TaskDef ran to completion through the fake backend.
	db, err := store.Open(filepath.Join(home, ".auto", "watch", "logs.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()
	completed, err := db.ListRunsByStates(context.Background(), model.RunCompleted)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	foundB := false
	for i := range completed {
		if completed[i].ProjectID == "projectb" && completed[i].TaskID == "run-b" {
			foundB = true
		}
	}
	if !foundB {
		all, _ := db.ListRunsByStates(context.Background(), model.RunPending, model.RunRunning, model.RunCompleted, model.RunFailed)
		t.Fatalf("expected Project B's run-b to complete; runs=%+v\nstderr=%s", all, errOut.String())
	}
}

// startOnceWithDefaultBackend runs `auto watch start --once` on a Host whose
// global watch settings carry the given default_backend, with one registered
// Project whose bash TaskDef has no backend field and fires every minute. The
// registry holds the real tmux Backend (never started here unless the default
// is ignored) plus a fake named "fake".
func startOnceWithDefaultBackend(t *testing.T, defaultBackend string) (fake *backendtest.Fake, home, stderr string, err error) {
	t.Helper()
	gitPath, lookErr := exec.LookPath("git")
	if lookErr != nil {
		t.Skip("git not available")
	}
	home = t.TempDir()
	t.Setenv("HOME", home)
	if _, _, _, hostErr := watchconfig.EnsureHostFile(); hostErr != nil {
		t.Fatalf("ensure host file: %v", hostErr)
	}
	repo := filepath.Join(t.TempDir(), "proj")
	initGitRepoAt(t, gitPath, repo)
	writeTestFile(t, filepath.Join(repo, ".auto", "watch", "project.json"),
		`{"id":"proj","tasks":{"run-it":{"type":"bash","command":"echo ok"}},`+
			`"triggers":{"m":{"type":"cron","when":"* * * * *","tasks":["run-it"]}}}`)
	regPath, pathErr := watchconfig.ProjectsPath()
	if pathErr != nil {
		t.Fatalf("projects path: %v", pathErr)
	}
	writeTestFile(t, regPath, fmt.Sprintf(`{"projects":[{"id":"proj","path":%q}]}`, repo))
	settingsPath, pathErr := watchconfig.SettingsPath()
	if pathErr != nil {
		t.Fatalf("settings path: %v", pathErr)
	}
	writeTestFile(t, settingsPath, fmt.Sprintf(`{"default_backend":%q}`, defaultBackend))

	// Keep the real tmux off PATH: if the default were ignored the run would
	// fail to start rather than touch a tmux server.
	binDir := t.TempDir()
	if linkErr := os.Symlink(gitPath, filepath.Join(binDir, "git")); linkErr != nil {
		t.Fatal(linkErr)
	}
	t.Setenv("PATH", binDir)

	fake = backendtest.New(0)
	fake.NameVal = "fake"
	var out, errOut bytes.Buffer
	application := app.New(&out, &errOut)
	application.CWD = repo
	application.Backends = backend.NewRegistry(&backend.Tmux{}, fake)
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"start", "--once"})
	err = rootCmd.ExecuteContext(context.Background())
	return fake, home, errOut.String(), err
}

// TestStartUsesDefaultBackendSetting: a TaskDef with no backend field runs on
// the Backend named by the global watch setting default_backend.
func TestStartUsesDefaultBackendSetting(t *testing.T) {
	fake, home, stderr, err := startOnceWithDefaultBackend(t, "fake")
	if err != nil {
		t.Fatalf("start --once: %v\nstderr: %s", err, stderr)
	}
	if fake.StartCount() != 1 {
		t.Fatalf("fake backend starts = %d, want 1\nstderr: %s", fake.StartCount(), stderr)
	}
	db, err := store.Open(filepath.Join(home, ".auto", "watch", "logs.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()
	runs, err := db.ListRunsByStates(context.Background(), model.RunPending, model.RunRunning, model.RunCompleted, model.RunFailed)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].Backend != "fake" || runs[0].State != model.RunCompleted {
		t.Fatalf("want one completed run on the fake backend, got %+v", runs)
	}
}

// TestStartFailsFastOnUnknownDefaultBackend: an unknown default_backend stops
// the start before any run is dispatched, naming the setting, the file, and
// the registered Backends.
func TestStartFailsFastOnUnknownDefaultBackend(t *testing.T) {
	fake, home, stderr, err := startOnceWithDefaultBackend(t, "zellij")
	if err == nil {
		t.Fatalf("start must fail on an unknown default_backend\nstderr: %s", stderr)
	}
	msg := err.Error()
	for _, want := range []string{"unknown_backend", "default_backend", "zellij", "fake, tmux", filepath.Join(home, ".auto", "watch", "settings.json")} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should contain %q, got:\n%s", want, msg)
		}
	}
	if fake.StartCount() != 0 {
		t.Fatalf("no run may start when the default backend is invalid, got %d", fake.StartCount())
	}
}

func initGitRepoAt(t *testing.T, gitPath, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStartUnbindableRPCAddr(t *testing.T) {
	_, repoRoot := setupDaemonEnv(t)

	// 192.0.2.1 is TEST-NET-1 (RFC 5737), never routable locally.
	var out, errOut bytes.Buffer
	application := app.New(&out, &errOut)
	application.CWD = repoRoot
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"start", "--rpc-addr", "tcp://192.0.2.1:1"})

	err := rootCmd.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("expected non-zero exit for unbindable addr")
	}
	combined := errOut.String() + err.Error()
	if !strings.Contains(combined, "bind RPC listener") {
		t.Fatalf("expected bind error, got err=%v stderr=%s", err, errOut.String())
	}
}

// TestDoctorReportsUnknownDefaultBackendLikeStart: with default_backend set to
// an unregistered name, `auto watch doctor` fails its watch_settings check
// naming the registered Backends and exits non-zero, and `auto watch start`
// fails with the same message and remediation.
func TestDoctorReportsUnknownDefaultBackendLikeStart(t *testing.T) {
	_, home, stderr, startErr := startOnceWithDefaultBackend(t, "zellij")
	if startErr == nil {
		t.Fatalf("start must fail on an unknown default_backend\nstderr: %s", stderr)
	}

	// A hook address nothing listens on, so the check never meets a real daemon.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hookAddr := ln.Addr().String()
	_ = ln.Close()

	fake := backendtest.New(0)
	fake.NameVal = "fake"
	var out, errOut bytes.Buffer
	application := app.New(&out, &errOut)
	application.CWD = t.TempDir()
	application.Backends = backend.NewRegistry(&backend.Tmux{}, fake)
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"doctor", "--json", "--hook-addr", hookAddr})
	doctorErr := rootCmd.ExecuteContext(context.Background())
	var exitErr *cli.ExitError
	if !errors.As(doctorErr, &exitErr) || exitErr.Code == 0 {
		t.Fatalf("doctor must exit non-zero, got err=%v\nstdout: %s", doctorErr, out.String())
	}

	var report struct {
		Status string              `json:"status"`
		Checks []model.DoctorCheck `json:"checks"`
		Stats  map[string]any      `json:"stats"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("doctor --json stdout is not JSON: %v\n%s", err, out.String())
	}
	if report.Status != "fail" || report.Stats == nil {
		t.Fatalf("want status fail with a stats object, got status=%q stats=%v", report.Status, report.Stats)
	}
	var settings *model.DoctorCheck
	for i := range report.Checks {
		if report.Checks[i].Name == "watch_settings" {
			settings = &report.Checks[i]
		}
	}
	if settings == nil || settings.Status != "fail" {
		t.Fatalf("want a failing watch_settings check, got %+v", report.Checks)
	}
	if !strings.Contains(settings.Message, "registered backends: fake, tmux") {
		t.Errorf("check must name the registered Backends, got: %s", settings.Message)
	}
	if !strings.Contains(settings.Message, "unknown_backend ($.default_backend): ") {
		t.Errorf("error path must read $.default_backend, got: %s", settings.Message)
	}
	if !strings.Contains(settings.Remediation, filepath.Join(home, ".auto", "watch", "settings.json")) {
		t.Errorf("remediation must name the file to fix, got: %s", settings.Remediation)
	}
	if want := settings.Message + "\n" + settings.Remediation; startErr.Error() != want {
		t.Errorf("start and doctor disagree:\nstart:  %s\ndoctor: %s", startErr.Error(), want)
	}
}

// TestStartOnceWritesHeartbeat: a once-tick records the heartbeat like every
// loop tick, so `auto watch health` does not call it stale afterwards.
func TestStartOnceWritesHeartbeat(t *testing.T) {
	_, home, stderr, err := startOnceWithDefaultBackend(t, "fake")
	if err != nil {
		t.Fatalf("start --once: %v\nstderr: %s", err, stderr)
	}
	data, err := os.ReadFile(filepath.Join(home, ".auto", "watch", "heartbeat.json"))
	if err != nil {
		t.Fatalf("start --once left no heartbeat: %v", err)
	}
	var hb struct {
		PID          int        `json:"pid"`
		LastOKTickAt *time.Time `json:"last_ok_tick_at"`
		LastError    string     `json:"last_error"`
	}
	if err := json.Unmarshal(data, &hb); err != nil {
		t.Fatalf("parse heartbeat: %v\n%s", err, data)
	}
	if hb.LastOKTickAt == nil || time.Since(*hb.LastOKTickAt) > time.Minute || hb.LastError != "" || hb.PID != os.Getpid() {
		t.Fatalf("want a fresh successful heartbeat from this process, got: %s", data)
	}
}

// TestStartAndDoctorAgreeOnBrokenInstanceID: a store instance id file that is
// malformed or unreadable stops `auto watch start` before any run starts, is
// never replaced by a silently new id, and is reported by `auto watch doctor`
// as a failing instance_id check carrying the same message.
func TestStartAndDoctorAgreeOnBrokenInstanceID(t *testing.T) {
	// A first start generates the id.
	_, home, stderr, err := startOnceWithDefaultBackend(t, "fake")
	if err != nil {
		t.Fatalf("first start failed: %v\nstderr: %s", err, stderr)
	}
	dbPath, err := watchconfig.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	idFile := store.InstanceIDPath(dbPath)
	if !strings.HasPrefix(idFile, filepath.Join(home, ".auto", "watch")) {
		t.Fatalf("instance id file %s is not in the watch dir", idFile)
	}
	original, err := os.ReadFile(idFile)
	if err != nil || len(strings.TrimSpace(string(original))) != 16 {
		t.Fatalf("first start left no instance id (%q, err=%v)", original, err)
	}

	breakages := map[string]func(t *testing.T){
		"malformed": func(t *testing.T) {
			writeTestFile(t, idFile, "not-an-id\n")
		},
		"unreadable": func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			writeTestFile(t, idFile, string(original))
			if err := os.Chmod(idFile, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(idFile, 0o644) })
		},
	}
	for name, breakIt := range breakages {
		t.Run(name, func(t *testing.T) {
			breakIt(t)
			before, _ := os.Stat(idFile)

			fake := backendtest.New(0)
			fake.NameVal = "fake"
			var out, errOut bytes.Buffer
			application := app.New(&out, &errOut)
			application.CWD = t.TempDir()
			application.Backends = backend.NewRegistry(&backend.Tmux{}, fake)
			rootCmd := cli.NewRootCmd(application)
			rootCmd.SetArgs([]string{"start", "--once"})
			startErr := rootCmd.ExecuteContext(context.Background())
			var exitErr *cli.ExitError
			if !errors.As(startErr, &exitErr) || exitErr.Code == 0 {
				t.Fatalf("start must exit non-zero on a %s instance id, got %v", name, startErr)
			}
			if !strings.Contains(startErr.Error(), idFile) {
				t.Errorf("start error must name the file, got: %s", startErr)
			}
			if fake.StartCount() != 0 {
				t.Fatalf("no run may start, got %d", fake.StartCount())
			}
			after, statErr := os.Stat(idFile)
			if statErr != nil || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
				t.Fatalf("the instance id file was rewritten (stat err=%v)", statErr)
			}

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			hookAddr := ln.Addr().String()
			_ = ln.Close()
			out.Reset()
			doctorCmd := cli.NewRootCmd(application)
			doctorCmd.SetArgs([]string{"doctor", "--json", "--hook-addr", hookAddr})
			if doctorErr := doctorCmd.ExecuteContext(context.Background()); !errors.As(doctorErr, &exitErr) || exitErr.Code == 0 {
				t.Fatalf("doctor must exit non-zero, got %v\nstdout: %s", doctorErr, out.String())
			}
			var report struct {
				Checks []model.DoctorCheck `json:"checks"`
			}
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatalf("doctor --json stdout is not JSON: %v\n%s", err, out.String())
			}
			var check *model.DoctorCheck
			for i := range report.Checks {
				if report.Checks[i].Name == "instance_id" {
					check = &report.Checks[i]
				}
			}
			if check == nil || check.Status != "fail" {
				t.Fatalf("want a failing instance_id check, got %+v", report.Checks)
			}
			if check.Message != startErr.Error() {
				t.Errorf("start and doctor disagree:\nstart:  %s\ndoctor: %s", startErr, check.Message)
			}
			if !strings.Contains(check.Remediation, idFile) {
				t.Errorf("remediation must name the file, got: %s", check.Remediation)
			}
		})
	}
}
