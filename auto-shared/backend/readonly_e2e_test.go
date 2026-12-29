package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Real kernel, real tmux, real systemd: no mocks and no Claude. These pin the
// operating-system behaviour the read-only launcher relies on. They are off
// unless AUTOWATCH_E2E=1; once on, a missing prerequisite FAILS.
//
//	TestReadOnlyE2E*      need unshare and tmux       (make test-readonly-e2e)
//	TestReadOnlySystemd*  need `systemctl --user` too (make test-readonly-systemd)

const (
	daemonHelperEnv    = "BACKEND_READONLY_DAEMON"
	daemonHelperDirEnv = "BACKEND_READONLY_DAEMON_DIR"
)

// roFixture is a throwaway git repo, and beside it an isolated HOME and a
// folder for whatever the read-only command reports.
type roFixture struct {
	t    *testing.T
	repo string // the path has a space, a quote and a dollar in it
	home string
	out  string
}

func requireReadOnlyE2E(t *testing.T, tools ...string) {
	t.Helper()
	if os.Getenv("AUTOWATCH_E2E") != "1" {
		t.Skip("set AUTOWATCH_E2E=1 to run the real read-only launcher e2e tests")
	}
	for _, tool := range append([]string{"bash", "git", "unshare", "mount"}, tools...) {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("AUTOWATCH_E2E=1 but a prerequisite is missing: %v", err)
		}
	}
	if probe := ProbeReadOnly(t.Context()); !probe.Available {
		t.Fatalf("AUTOWATCH_E2E=1 but the launcher cannot run here: %s\n%s", probe.Reason, probe.Remediation)
	}
}

func newROFixture(t *testing.T) *roFixture {
	t.Helper()
	base := t.TempDir()
	f := &roFixture{
		t:    t,
		repo: filepath.Join(base, "it's a $repo"),
		home: filepath.Join(base, "home"),
		out:  filepath.Join(base, "out"),
	}
	for _, dir := range []string{f.repo, f.home, f.out, filepath.Join(f.repo, "docs", "my reports"), filepath.Join(f.repo, "docs", "sibling")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", f.home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(f.home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX"} {
		t.Setenv(name, "") // restores the caller's value afterwards
		_ = os.Unsetenv(name)
	}
	f.write("tracked.txt", "one\n")
	f.write("docs/my reports/old.md", "old\n")
	f.write("docs/sibling/keep.md", "keep\n")
	f.git("init", "-q", "-b", "main")
	f.git("config", "user.email", "test@example.com")
	f.git("config", "user.name", "Test")
	f.git("add", "-A")
	f.git("commit", "-q", "-m", "first")
	f.git("branch", "other")
	return f
}

func (f *roFixture) write(rel, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.repo, rel), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *roFixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// wrap returns the read-only form of script. The script sees the repo as its
// working directory, and the report folder as $OUT.
func (f *roFixture) wrap(script string, writable ...string) string {
	f.t.Helper()
	command, err := ReadOnlyCommand(&ReadOnlySpec{
		RepoRoot: f.repo,
		Writable: writable,
		Command:  "OUT=" + ShellJoin(f.out) + "\n" + script,
	})
	if err != nil {
		f.t.Fatalf("ReadOnlyCommand: %v", err)
	}
	return command
}

func (f *roFixture) command(script string, writable ...string) *exec.Cmd {
	f.t.Helper()
	cmd := exec.Command("bash", "-c", f.wrap(script, writable...)) //nolint:gosec // test script
	cmd.Dir = f.repo
	return cmd
}

// run executes script read-only and returns its combined output and exit code.
func (f *roFixture) run(script string, writable ...string) (string, int) {
	f.t.Helper()
	cmd := f.command(script, writable...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		f.t.Fatalf("run: %v", err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func (f *roFixture) mustRun(script string, writable ...string) string {
	f.t.Helper()
	out, code := f.run(script, writable...)
	if code != 0 {
		f.t.Fatalf("exit %d, want 0; output:\n%s", code, out)
	}
	return out
}

// snapshot is every path in the repo, .git included, with mode and content hash.
func (f *roFixture) snapshot() map[string]string {
	f.t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(f.repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := ""
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			hash := sha256.Sum256(data)
			sum = hex.EncodeToString(hash[:])
		}
		files[path] = info.Mode().String() + " " + sum
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return files
}

func (f *roFixture) assertUnchanged(before map[string]string) {
	f.t.Helper()
	after := f.snapshot()
	for path, want := range before {
		if got, ok := after[path]; !ok || got != want {
			f.t.Errorf("%s changed: %q -> %q (present: %t)", path, want, got, ok)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			f.t.Errorf("%s was created", path)
		}
	}
}

func (f *roFixture) readOut(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.out, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

func (f *roFixture) waitOut(name string) string {
	f.t.Helper()
	path := filepath.Join(f.out, name)
	waitFor(f.t, name+" to be written", func() bool {
		data, err := os.ReadFile(path)
		return err == nil && strings.HasSuffix(string(data), "\n")
	})
	return f.readOut(name)
}

func (f *roFixture) waitPID(name string) int {
	f.t.Helper()
	pid, err := strconv.Atoi(f.waitOut(name))
	if err != nil {
		f.t.Fatal(err)
	}
	return pid
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// alive reports whether pid is a live process (a zombie is not).
func alive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(data), ") ")
	return !strings.HasPrefix(rest, "Z") && !strings.HasPrefix(rest, "X")
}

func assertAllGone(t *testing.T, pids map[string]int) {
	t.Helper()
	for name, pid := range pids {
		waitFor(t, fmt.Sprintf("%s (pid %d) to end", name, pid), func() bool { return !alive(pid) })
	}
}

// longRun is a command that records its own pid, a child's and a grandchild's,
// says whether it could write to the repo, then hangs.
const longRun = `
if touch blocked-by-readonly 2>/dev/null; then echo writable > "$OUT/repo"; else echo readonly > "$OUT/repo"; fi
bash -c 'bash -c "echo \$\$ > \"\$1/grandchild.tmp\"; mv \"\$1/grandchild.tmp\" \"\$1/grandchild\"; sleep 300; :" grandchild "$1" &
  echo $$ > "$1/child"; wait; :' child "$OUT" &
echo $$ > "$OUT/inner"
wait
:`

func (f *roFixture) waitLongRun() map[string]int {
	f.t.Helper()
	pids := map[string]int{}
	for _, name := range []string{"inner", "child", "grandchild"} {
		pids[name] = f.waitPID(name)
		if !alive(pids[name]) {
			f.t.Fatalf("%s is not running before the stop, so the test proves nothing", name)
		}
		// Whatever happens, leave nothing behind on the Host.
		f.t.Cleanup(func() {
			if alive(pids[name]) {
				_ = syscall.Kill(pids[name], syscall.SIGKILL)
			}
		})
	}
	if got := f.waitOut("repo"); got != "readonly" {
		f.t.Fatalf("the long run found the repo %s", got)
	}
	return pids
}

// Test 1.
func TestReadOnlyE2EBlocksChangesInsideRepo(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	f.write("untracked.txt", "untracked\n") // git status has something to say
	abs := ShellJoin(f.repo)
	attempts := map[string]string{
		"create":          `touch new.txt`,
		"create absolute": `touch ` + abs + `/new.txt`,
		"create in .git":  `touch .git/new`,
		"append":          `echo two >> tracked.txt`,
		"delete":          `rm -f tracked.txt`,
		"rename":          `mv tracked.txt moved.txt`,
		"chmod":           `chmod 600 tracked.txt`,
		"mkdir":           `mkdir newdir`,
		"checkout":        `git checkout -q other`,
		"commit":          `git commit -q --allow-empty -m nope`,
		"worktree add":    `git worktree add -q "$OUT/wt" -b wt`,
	}
	head, status := f.git("rev-parse", "HEAD", "--abbrev-ref", "HEAD"), f.git("status", "--porcelain")
	before := f.snapshot()
	for name, script := range attempts {
		t.Run(name, func(t *testing.T) {
			out, code := f.run(script)
			if code == 0 {
				t.Errorf("%s succeeded in a read-only repo", script)
			}
			if code == ReadOnlySetupExitCode {
				t.Errorf("the launcher failed, so the command was never tried: %s", out)
			}
			if !strings.Contains(out, "Read-only file system") {
				t.Errorf("%s failed for another reason: %s", script, out)
			}
		})
	}
	f.assertUnchanged(before)
	if got := f.git("rev-parse", "HEAD", "--abbrev-ref", "HEAD"); got != head {
		t.Errorf("HEAD moved: %s -> %s", head, got)
	}
	if got := f.git("status", "--porcelain"); got != status {
		t.Errorf("git status changed: %q -> %q", status, got)
	}
}

// Test 2.
func TestReadOnlyE2EAllowsReadsAndWritesOutside(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	f.write("untracked.txt", "untracked\n")
	before := f.snapshot()
	out := f.mustRun(`set -e
cat tracked.txt
git status --porcelain
git log --format=%s
echo home > "$HOME/note"
tmp=$(mktemp -d "$OUT/tmp.XXXX"); echo temp > "$tmp/note"; cat "$tmp/note"`)
	for _, want := range []string{"one\n", "?? untracked.txt\n", "first\n", "temp\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if data, err := os.ReadFile(filepath.Join(f.home, "note")); err != nil || string(data) != "home\n" {
		t.Errorf("write to $HOME = %q, %v", data, err)
	}
	f.assertUnchanged(before)
}

// Test 3.
func TestReadOnlyE2EWritableFolder(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	const folder = "docs/my reports"
	out := f.mustRun(`set -e
cd "docs/my reports"
echo new > new.md
mkdir -p a/b/c && echo deep > a/b/c/deep.md
echo replaced > old.md.tmp && mv old.md.tmp old.md
for blocked in ../sibling/x ../x ../../x ../../.git/x; do
  if touch "$blocked" 2>/dev/null; then echo "WROTE $blocked"; fi
done
if mv new.md ../sibling/ 2>/dev/null; then echo "MOVED out"; fi`, folder)
	if out != "" {
		t.Errorf("a write outside the writable folder worked:\n%s", out)
	}
	for rel, want := range map[string]string{"new.md": "new\n", "a/b/c/deep.md": "deep\n", "old.md": "replaced\n"} {
		if data, err := os.ReadFile(filepath.Join(f.repo, folder, rel)); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", rel, data, err, want)
		}
	}
	// Two folders, one inside the other.
	f.mustRun(`touch docs/two "docs/my reports/two"`, folder, "docs")
}

// Test 4.
func TestReadOnlyE2EKeepsCallerIdentityAndStaysReadOnly(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	t.Setenv("RO_TEST_VALUE", "it's $HOME \"kept\"")
	t.Setenv("root", "caller's") // a name a careless wrapper script would reuse
	out := f.mustRun(`id -u; id -g; printf '%s\n' "$HOME" "$PATH" "$RO_TEST_VALUE" "$root" "$PWD"`)
	want := []string{
		strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid()),
		f.home, os.Getenv("PATH"), "it's $HOME \"kept\"", "caller's", f.repo,
	}
	if got := strings.Split(strings.TrimSpace(out), "\n"); !slices.Equal(got, want) {
		t.Errorf("inside the namespace:\n got %q\nwant %q", got, want)
	}

	before := f.snapshot()
	attempts := map[string]string{
		"child":                 `bash -c 'touch x; exit $?'; exit $?`,
		"grandchild":            `bash -c 'bash -c "touch x; exit \$?"; exit $?'; exit $?`,
		"remount":               `mount -o remount,bind,rw "$PWD" && cd "$PWD" && touch x`,
		"umount":                `umount "$PWD" && cd "$PWD" && touch x`,
		"lazy umount":           `umount -l "$PWD" && cd "$PWD" && touch x`,
		"remount as inner root": `unshare --user --map-root-user --mount bash -c 'mount -o remount,bind,rw "$PWD" && cd "$PWD" && touch x'`,
		"umount as inner root":  `unshare --user --map-root-user --mount bash -c 'umount "$PWD" && cd "$PWD" && touch x'`,
	}
	for name, script := range attempts {
		t.Run(name, func(t *testing.T) {
			if out, code := f.run(script); code == 0 || code == ReadOnlySetupExitCode {
				t.Errorf("exit %d for %s: %s", code, script, out)
			}
		})
	}
	f.assertUnchanged(before)
}

// Test 5.
func TestReadOnlyE2ERepoStaysWritableForOthers(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	cmd := f.command(`echo $$ > "$OUT/ready"
until [ -e from-outside.txt ]; do sleep 0.05; done
cat from-outside.txt > "$OUT/seen"
until [ -e "$OUT/finish" ]; do sleep 0.05; done`, "docs/sibling")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	pid := f.waitPID("ready")
	if n := len(namespacesMounting(t, f.repo)); n == 0 {
		t.Fatalf("no mount of the repo is visible in pid %d, so the check below proves nothing", pid)
	}
	f.write("from-outside.txt", "hello\n")
	if got := f.waitOut("seen"); got != "hello" {
		t.Errorf("the run saw %q", got)
	}
	f.git("add", "from-outside.txt")
	f.git("commit", "-q", "-m", "while the run is active")

	if err := os.WriteFile(filepath.Join(f.out, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if left := namespacesMounting(t, f.repo); len(left) != 0 {
		t.Errorf("the repo is still mounted for pids %v", left)
	}
}

// namespacesMounting returns the readable processes that have a mount whose
// path contains path in their mount namespace.
func namespacesMounting(t *testing.T, path string) []string {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/mountinfo")
	if err != nil || len(files) == 0 {
		t.Fatalf("read /proc: %v", err)
	}
	escaped := strings.ReplaceAll(path, " ", `\040`)
	var pids []string
	for _, file := range files {
		if data, err := os.ReadFile(file); err == nil && strings.Contains(string(data), escaped) {
			pids = append(pids, filepath.Base(filepath.Dir(file)))
		}
	}
	return pids
}

// startReadOnlyRun starts script the way the daemon will: the read-only command
// inside the shared launch script, through the real tmux Backend.
func startReadOnlyRun(f *roFixture, tm *Tmux, script string, writable ...string) (Binding, string) {
	f.t.Helper()
	runDir := filepath.Join(f.out, "run")
	binding, err := launchReadOnly(tm, f.repo, runDir, f.wrap(script, writable...))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tm.Stop(context.Background(), binding) })
	return binding, runDir
}

func launchReadOnly(tm *Tmux, repo, runDir, command string) (Binding, error) {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return Binding{}, err
	}
	script, err := WriteLaunchScript(&LaunchSpec{
		RunDir:     runDir,
		WorkDir:    repo,
		Command:    command,
		OutputPath: filepath.Join(runDir, "output.log"),
		ExitPath:   filepath.Join(runDir, ExitCodeFile),
	})
	if err != nil {
		return Binding{}, err
	}
	return tm.Start(context.Background(), &StartSpec{
		Name: "autowatch-test-readonly", WorkDir: repo, LaunchScript: script, RunDir: runDir, Owner: "backend-test",
	})
}

// requirePrivateTmux is requireTmux plus the end of the private server.
func requirePrivateTmux(t *testing.T) {
	t.Helper()
	requireTmux(t)
	socket := filepath.Join(os.Getenv("TMUX_TMPDIR"), fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() }) //nolint:gosec // the private socket, by path
}

// Test 6.
func TestReadOnlyE2EStopEndsWholeRun(t *testing.T) {
	requireReadOnlyE2E(t, "tmux")
	ctx := context.Background()
	parentOf := func(t *testing.T, pid int) int {
		t.Helper()
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(string(data), ") ")
		ppid, err := strconv.Atoi(strings.Fields(rest)[1])
		if err != nil {
			t.Fatal(err)
		}
		return ppid
	}
	// The launcher only execs, so the inner shell has the wrapper's own pid and
	// launch.sh is its parent.
	cases := map[string]func(t *testing.T, inner int) int{
		"stop":                             nil,
		"stop after launch.sh is killed":   parentOf,
		"stop after the wrapper is killed": func(_ *testing.T, inner int) int { return inner },
	}
	for name, victim := range cases {
		t.Run(name, func(t *testing.T) {
			f := newROFixture(t)
			requirePrivateTmux(t)
			tm := &Tmux{}
			binding, runDir := startReadOnlyRun(f, tm, longRun)
			pids := f.waitLongRun()
			if cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", parentOf(t, pids["inner"]))); !strings.Contains(string(cmdline), "launch.sh") {
				t.Fatalf("the inner command's parent is %q, not launch.sh", cmdline)
			}
			if st, err := tm.Status(ctx, binding, runDir); err != nil || st.State != StatusRunning {
				t.Fatalf("Status before Stop = %+v, %v", st, err)
			}
			if victim != nil {
				if err := syscall.Kill(victim(t, pids["inner"]), syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
			if err := tm.Stop(ctx, binding); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			assertAllGone(t, pids)
			if left := namespacesMounting(t, f.repo); len(left) != 0 {
				t.Errorf("the repo is still mounted for pids %v", left)
			}
		})
	}
}

// The completion contract stays with launch.sh, outside the namespace: it works
// even for a run directory inside the read-only repo, and $RUN_DIR still
// reaches the command.
func TestReadOnlyE2ECompletionContract(t *testing.T) {
	requireReadOnlyE2E(t, "tmux")
	f := newROFixture(t)
	requirePrivateTmux(t)
	tm := &Tmux{}
	// tmux hands the launch script's path to a shell, so this one is plain.
	plain := filepath.Join(filepath.Dir(f.repo), "plain")
	if err := os.Rename(f.repo, plain); err != nil {
		t.Fatal(err)
	}
	f.repo = plain
	runDir := filepath.Join(f.repo, "run")
	command, err := ReadOnlyCommand(&ReadOnlySpec{
		RepoRoot: f.repo,
		RunDir:   runDir,
		Command:  `cat "$RUN_DIR/prompt.txt"; touch "$RUN_DIR/x" 2>/dev/null && echo WROTE; sh -c 'exit 7'`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("run/prompt.txt", "the prompt\n")
	binding, err := launchReadOnly(tm, f.repo, runDir, command)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tm.Stop(context.Background(), binding) })
	st := waitStatus(t, tm, binding, runDir, StatusExited)
	if st.ExitCode == nil || *st.ExitCode != 7 {
		t.Errorf("exit code = %v, want 7", st.ExitCode)
	}
	waitFor(t, "output.log", func() bool {
		data, _ := os.ReadFile(filepath.Join(runDir, "output.log"))
		return string(data) == "the prompt\n"
	})
}

// The herdr adapter with the fake herdr CLI and the real launcher: a read-only
// run in the primary checkout is a tab in the Project's own Space, never a
// worktree Space, and the completion contract holds.
func TestReadOnlyE2EHerdrRun(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	fake := newFakeHerdr(t)
	var space string
	fake.edit(func(st *fakeState) {
		space, _, _ = st.addSpace("project")
		st.Sources[f.repo] = space
	})
	before := f.snapshot()
	runDir := t.TempDir()
	script, err := WriteLaunchScript(&LaunchSpec{
		RunDir:     runDir,
		WorkDir:    f.repo,
		Command:    f.wrap(`(: > blocked) 2>/dev/null && exit 9; pwd > "$OUT/cwd"; exit 3`),
		OutputPath: filepath.Join(runDir, "output.log"),
		ExitPath:   filepath.Join(runDir, ExitCodeFile),
	})
	if err != nil {
		t.Fatalf("WriteLaunchScript: %v", err)
	}
	h := &Herdr{}
	binding, err := h.Start(t.Context(), &StartSpec{
		Name: "autowatch-run-1--audit", WorkDir: f.repo, ProjectPath: f.repo, LaunchScript: script, RunDir: runDir, Owner: "proj-a",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if target, _ := parseHerdrTarget(binding.Target); target.Workspace != space || len(fake.called("worktree", "open")) != 0 {
		t.Fatalf("target = %+v, want a tab in the Project's Space %s and no worktree Space", target, space)
	}
	if st := mustStatus(t, h, binding, runDir); st.State != StatusExited || st.ExitCode == nil || *st.ExitCode != 3 {
		t.Fatalf("status = %+v, want exited 3", st)
	}
	if got := strings.TrimSpace(f.readOut("cwd")); got != f.repo {
		t.Fatalf("cwd = %q, want %q", got, f.repo)
	}
	f.assertUnchanged(before)
}

// Test 7.
func TestReadOnlyE2EFailsClosed(t *testing.T) {
	requireReadOnlyE2E(t)
	const marker = `touch "$OUT/ran"`
	outside := t.TempDir()
	cases := map[string]struct {
		setup    func(t *testing.T, f *roFixture)
		writable []string
		want     string
	}{
		"missing writable folder": {nil, []string{"docs/missing"}, "docs/missing"},
		"one of two missing":      {nil, []string{"docs/sibling", "docs/missing"}, "docs/missing"},
		"writable is a file":      {nil, []string{"tracked.txt"}, "tracked.txt"},
		"writable links outside the repo": {func(t *testing.T, f *roFixture) {
			t.Helper()
			if err := os.Symlink(outside, filepath.Join(f.repo, "link")); err != nil {
				t.Fatal(err)
			}
		}, []string{"link"}, "not inside"},
		"writable links into .git": {func(t *testing.T, f *roFixture) {
			t.Helper()
			if err := os.Symlink(".git", filepath.Join(f.repo, "link")); err != nil {
				t.Fatal(err)
			}
		}, []string{"link"}, ".git"},
		"linked worktree, whose git folder is elsewhere": {func(t *testing.T, f *roFixture) {
			t.Helper()
			wt := filepath.Join(filepath.Dir(f.repo), "wt")
			f.git("worktree", "add", "-q", wt, "-b", "wt")
			f.repo = wt
		}, nil, "primary checkout"},
		"unshare not on PATH": {func(t *testing.T, _ *roFixture) {
			t.Helper()
			t.Setenv("PATH", pathWithout(t, "unshare"))
		}, nil, "unshare"},
		"mount not on PATH": {func(t *testing.T, _ *roFixture) {
			t.Helper()
			t.Setenv("PATH", pathWithout(t, "mount"))
		}, nil, "mount"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newROFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			out, code := f.run(marker, tc.writable...)
			if code == 0 {
				t.Errorf("exit 0, want a failure; output:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output does not mention %q:\n%s", tc.want, out)
			}
			if _, err := os.Stat(filepath.Join(f.out, "ran")); !os.IsNotExist(err) {
				t.Errorf("the inner command ran (stat: %v)", err)
			}
		})
	}
	// The marker is a fair witness: it does appear when the launcher works.
	f := newROFixture(t)
	f.mustRun(marker)
	if _, err := os.Stat(filepath.Join(f.out, "ran")); err != nil {
		t.Error(err)
	}
}

// Mounts inside the repo (a volume on a subfolder) are read-only too. The
// volume needs privileges to create, so the whole launch runs in an outer user
// and mount namespace that has one.
func TestReadOnlyE2ECoversMountsInsideRepo(t *testing.T) {
	requireReadOnlyE2E(t)
	f := newROFixture(t)
	inner := f.wrap(`touch docs/sibling/x 2>/dev/null && echo "WROTE to the volume"
touch "docs/my reports/x" && echo "wrote to the writable folder"`, "docs/my reports")
	outer := `mount -t tmpfs -o nosuid,nodev tmpfs docs/sibling && mount -t tmpfs tmpfs "docs/my reports" && ` + inner
	cmd := exec.Command("unshare", "--user", "--map-root-user", "--mount", "bash", "-c", outer) //nolint:gosec // test script
	cmd.Dir = f.repo
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "wrote to the writable folder\n" {
		t.Errorf("err = %v, output:\n%s", err, out)
	}
}

// --- systemd ---

func requireSystemdE2E(t *testing.T) {
	t.Helper()
	requireReadOnlyE2E(t, "tmux", "systemctl", "systemd-run")
	if out, err := exec.Command("systemctl", "--user", "show-environment").CombinedOutput(); err != nil {
		t.Fatalf("AUTOWATCH_E2E=1 but there is no systemd user session: %v: %s", err, out)
	}
}

// transientUnit returns a unique unit name and stops that unit, and only that
// unit, when the test ends.
func transientUnit(t *testing.T) string {
	t.Helper()
	unit := fmt.Sprintf("auto-readonly-test-%d-%d.service", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		_ = exec.Command("systemctl", "--user", "stop", unit).Run()         //nolint:gosec // generated name
		_ = exec.Command("systemctl", "--user", "reset-failed", unit).Run() //nolint:gosec // generated name
	})
	return unit
}

// readOnlyDaemonMain stands in for the daemon inside a --user service: it starts
// the prepared command through tmux and stays up until the service is stopped.
func readOnlyDaemonMain(dir string) int {
	tm := &Tmux{}
	report := func(name, text string) {
		tmp := filepath.Join(dir, name+".tmp")
		if err := os.WriteFile(tmp, []byte(text+"\n"), 0o600); err == nil {
			_ = os.Rename(tmp, filepath.Join(dir, name))
		}
	}
	command, err := os.ReadFile(filepath.Join(dir, "command"))
	if err != nil {
		report("status", err.Error())
		return 1
	}
	repo, err := os.ReadFile(filepath.Join(dir, "repo-path"))
	if err != nil {
		report("status", err.Error())
		return 1
	}
	runDir := filepath.Join(dir, "run")
	binding, err := launchReadOnly(tm, string(repo), runDir, string(command))
	if err != nil {
		report("status", "start: "+err.Error())
		return 1
	}
	for {
		st, err := tm.Status(context.Background(), binding, runDir)
		if err != nil {
			report("status", "status: "+err.Error())
		} else if st.State == StatusExited && st.ExitCode != nil {
			report("status", "exited "+strconv.Itoa(*st.ExitCode))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// startDaemonService runs readOnlyDaemonMain in a transient --user service with
// the HOME, PATH and stop behaviour of autowatch.service (see
// auto-watch/internal/daemoninstall).
func startDaemonService(f *roFixture, script string) (unit, path string) {
	f.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal(err)
	}
	for name, content := range map[string]string{"command": f.wrap(script), "repo-path": f.repo} {
		if err := os.WriteFile(filepath.Join(f.out, name), []byte(content), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	unit = transientUnit(f.t)
	path = f.home + "/.local/bin:/usr/local/bin:/usr/bin:/bin"
	cmd := exec.Command("systemd-run", "--user", "--collect", "--quiet", "--unit="+unit, //nolint:gosec // test binary
		"--property=Type=simple", "--property=KillMode=control-group", "--working-directory="+f.home,
		"--setenv=HOME="+f.home, "--setenv=PATH="+path,
		"--setenv=TMUX=", "--setenv=TMUX_TMPDIR="+os.Getenv("TMUX_TMPDIR"),
		"--setenv="+daemonHelperEnv+"=1", "--setenv="+daemonHelperDirEnv+"="+f.out,
		exe)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("systemd-run: %v: %s", err, out)
	}
	return unit, path
}

// Test 8.
func TestReadOnlySystemdRunsInsideUserService(t *testing.T) {
	requireSystemdE2E(t)
	f := newROFixture(t)
	requirePrivateTmux(t)
	before := f.snapshot()
	_, path := startDaemonService(f, `
{ id -u; printf '%s\n' "$HOME" "$PATH" "$PWD"; git log --format=%s; } > "$OUT/identity.tmp"
touch x 2> "$OUT/refused"
mv "$OUT/identity.tmp" "$OUT/identity"
sh -c 'exit 5'`)
	if got := f.waitOut("status"); got != "exited 5" {
		t.Fatalf("status = %q, want the inner exit code", got)
	}
	want := strings.Join([]string{strconv.Itoa(os.Getuid()), f.home, path, f.repo, "first"}, "\n")
	if got := f.readOut("identity"); got != want {
		t.Errorf("inside the service:\n%s\nwant:\n%s", got, want)
	}
	if got := f.readOut("refused"); !strings.Contains(got, "Read-only file system") {
		t.Errorf("write to the repo: %q", got)
	}
	f.assertUnchanged(before)
}

// Test 9. The tmux server is in the service's control group, so KillMode ends
// it; the run then ends because its terminal hangs up. The run itself may not be
// in that control group: a tmux built with systemd support (3.4 on Ubuntu 24.04)
// puts each pane in a tmux-spawn-*.scope of its own. So stopping the service ends
// only runs whose tmux server the service started.
func TestReadOnlySystemdStoppingServiceEndsRun(t *testing.T) {
	requireSystemdE2E(t)
	f := newROFixture(t)
	requirePrivateTmux(t)
	unit, _ := startDaemonService(f, longRun)
	pids := f.waitLongRun()
	pids["tmux server"] = tmuxServerPID(t)
	if got := cgroupOf(t, pids["tmux server"]); !strings.HasSuffix(got, "/"+unit) {
		t.Fatalf("the tmux server is in %s, not in %s, so the test proves nothing", got, unit)
	}
	t.Logf("the run is in %s", cgroupOf(t, pids["inner"]))
	if out, err := exec.Command("systemctl", "--user", "stop", unit).CombinedOutput(); err != nil { //nolint:gosec // generated name
		t.Fatalf("stop %s: %v: %s", unit, err, out)
	}
	assertAllGone(t, pids)
	if left := namespacesMounting(t, f.repo); len(left) != 0 {
		t.Errorf("the repo is still mounted for pids %v", left)
	}
}

func tmuxServerPID(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("tmux", "list-sessions", "-F", "#{pid}").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func cgroupOf(t *testing.T, pid int) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// Test 10 characterises the option that was rejected (bead auto-rorv).
func TestReadOnlySystemdRunLeavesProcessAlive(t *testing.T) {
	requireSystemdE2E(t)
	for name, sig := range map[string]syscall.Signal{"TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP, "KILL": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			f := newROFixture(t)
			unit := transientUnit(t)
			// A file, because systemd expands $ in a unit's arguments.
			script := filepath.Join(f.out, "long-run.sh")
			if err := os.WriteFile(script, []byte("OUT=$1"+longRun), 0o600); err != nil {
				t.Fatal(err)
			}
			client := exec.Command("systemd-run", "--user", "--pipe", "--wait", "--collect", "--quiet", "--unit="+unit, //nolint:gosec // test script
				"--property=ReadOnlyPaths="+strconv.Quote(f.repo), "--working-directory="+f.repo,
				"bash", script, f.out)
			if err := client.Start(); err != nil {
				t.Fatal(err)
			}
			pids := f.waitLongRun()
			if err := client.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			_ = client.Wait()
			time.Sleep(2 * time.Second) // time for systemd to act, if it ever does
			for who, pid := range pids {
				if !alive(pid) {
					t.Errorf("%s ended with the systemd-run client (SIG%s). Until systemd 255 it stayed alive, which is why the read-only launcher uses unshare: revisit that decision in bead auto-rorv", who, name)
				}
			}
		})
	}
}
