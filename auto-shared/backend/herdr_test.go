package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The default tests never call a real herdr. They put a fake `herdr` on PATH:
// a shell shim that re-executes this test binary with fakeHerdrEnv set, which
// TestMain routes to fakeHerdrMain. The fake keeps its Spaces, tabs and panes
// in a JSON file under a per-test directory and answers in herdr 0.9.0's JSON
// envelope, so CI needs no herdr. The one test that calls the real CLI is
// TestHerdrRealCLI, off unless AUTOWATCH_HERDR_E2E=1.

const (
	fakeHerdrEnv    = "BACKEND_FAKE_HERDR"
	fakeHerdrDirEnv = "BACKEND_FAKE_HERDR_DIR"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeHerdrEnv) == "1" {
		os.Exit(fakeHerdrMain(os.Args[1:]))
	}
	if os.Getenv(daemonHelperEnv) == "1" { // see readonly_e2e_test.go
		os.Exit(readOnlyDaemonMain(os.Getenv(daemonHelperDirEnv)))
	}
	os.Exit(m.Run())
}

type fakePane struct {
	Tab       string `json:"tab"`
	Workspace string `json:"workspace"`
	Terminal  string `json:"terminal"`
	Label     string `json:"label"`
	Agent     string `json:"agent"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	Seq       int64  `json:"seq"`
}

type fakeTab struct {
	Workspace string `json:"workspace"`
	Label     string `json:"label"`
}

type fakeState struct {
	Next   int                  `json:"next"`
	Spaces map[string]string    `json:"spaces"` // id -> label
	Tabs   map[string]fakeTab   `json:"tabs"`
	Panes  map[string]*fakePane `json:"panes"`
	// Sources maps a checkout path to the id of its open Space.
	Sources map[string]string `json:"sources"`
}

func loadFakeState(dir string) *fakeState {
	st := &fakeState{}
	if data, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		_ = json.Unmarshal(data, st)
	}
	if st.Spaces == nil {
		st.Spaces = map[string]string{}
	}
	if st.Tabs == nil {
		st.Tabs = map[string]fakeTab{}
	}
	if st.Panes == nil {
		st.Panes = map[string]*fakePane{}
	}
	if st.Sources == nil {
		st.Sources = map[string]string{}
	}
	return st
}

func (st *fakeState) save(dir string) {
	data, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "state.json"), data, 0o644)
}

// addSpace creates a Space with one tab and one pane, as herdr does.
func (st *fakeState) addSpace(label string) (ws, tab, pane string) {
	st.Next++
	ws = fmt.Sprintf("w%d", st.Next)
	st.Spaces[ws] = label
	tab, pane = st.addTab(ws, "1")
	return ws, tab, pane
}

func (st *fakeState) addTab(ws, label string) (tab, pane string) {
	st.Next++
	tab = fmt.Sprintf("%s:t%d", ws, st.Next)
	pane = fmt.Sprintf("%s:p%d", ws, st.Next)
	st.Tabs[tab] = fakeTab{Workspace: ws, Label: label}
	st.Panes[pane] = &fakePane{Tab: tab, Workspace: ws, Terminal: fmt.Sprintf("term_%d", st.Next)}
	return tab, pane
}

// closeTab closes a tab and its panes and, as herdr does, the Space too when
// that was its last tab.
func (st *fakeState) closeTab(tab string) {
	ws := st.Tabs[tab].Workspace
	delete(st.Tabs, tab)
	for id, p := range st.Panes {
		if p.Tab == tab {
			delete(st.Panes, id)
		}
	}
	for _, t := range st.Tabs {
		if t.Workspace == ws {
			return
		}
	}
	st.closeSpace(ws)
}

func (st *fakeState) closeSpace(ws string) {
	delete(st.Spaces, ws)
	for path, id := range st.Sources {
		if id == ws {
			delete(st.Sources, path)
		}
	}
	for id, t := range st.Tabs {
		if t.Workspace == ws {
			delete(st.Tabs, id)
		}
	}
	for id, p := range st.Panes {
		if p.Workspace == ws {
			delete(st.Panes, id)
		}
	}
}

func fakePaneJSON(id string, p *fakePane) map[string]any {
	out := map[string]any{"pane_id": id, "tab_id": p.Tab, "workspace_id": p.Workspace, "terminal_id": p.Terminal, "agent_status": "unknown"}
	if p.Label != "" {
		out["label"] = p.Label
	}
	if p.Agent != "" {
		out["agent"], out["agent_status"] = p.Agent, p.Status
	}
	return out
}

// fakeHerdrMain is the fake herdr CLI. A file named fail-<cmd>-<sub> (or
// fail-all) in the state directory makes that command fail: its content is
// the herdr error code to answer with, or "hang" to never answer, or "garbage"
// to print something that is not the JSON envelope.
func fakeHerdrMain(args []string) int {
	dir := os.Getenv(fakeHerdrDirEnv)
	if dir == "" || len(args) < 2 {
		fmt.Fprintln(os.Stderr, "fake herdr: bad invocation")
		return 2
	}
	id := "cli:" + args[0] + ":" + args[1]
	if line, err := json.Marshal(args); err == nil {
		if f, ferr := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); ferr == nil {
			_, _ = f.Write(append(line, '\n'))
			_ = f.Close()
		}
	}
	fail := func(code string) int {
		// herdr 0.9.0 prints its error envelope on stderr and exits 1.
		fmt.Fprintf(os.Stderr, `{"error":{"code":%q,"message":%q},"id":%q}`+"\n", code, code+" (fake)", id)
		return 1
	}
	ok := func(result map[string]any) int {
		out, err := json.Marshal(map[string]any{"id": id, "result": result})
		if err != nil {
			panic(err)
		}
		fmt.Println(string(out))
		return 0
	}
	for _, name := range []string{"fail-all", "fail-" + args[0] + "-" + args[1]} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		switch mode := strings.TrimSpace(string(data)); mode {
		case "hang":
			time.Sleep(time.Minute)
			return 1
		case "garbage":
			fmt.Println("this is not json")
			return 0
		default:
			return fail(mode)
		}
	}

	flags := map[string]string{}
	var pos []string
	rest := args[2:]
	for i := 0; i < len(rest); i++ {
		switch a := rest[i]; {
		case a == "--no-focus":
			flags["no-focus"] = "1"
		case strings.HasPrefix(a, "--") && i+1 < len(rest):
			flags[strings.TrimPrefix(a, "--")] = rest[i+1]
			i++
		default:
			pos = append(pos, a)
		}
	}
	arg := func(i int) string {
		if i < len(pos) {
			return pos[i]
		}
		return ""
	}

	st := loadFakeState(dir)
	defer st.save(dir)
	created := func(ws, tab, pane string) map[string]any {
		return map[string]any{
			"workspace": map[string]any{"workspace_id": ws, "label": st.Spaces[ws]},
			"tab":       map[string]any{"tab_id": tab, "workspace_id": ws, "label": st.Tabs[tab].Label},
			"root_pane": fakePaneJSON(pane, st.Panes[pane]),
		}
	}

	switch args[0] + " " + args[1] {
	case "worktree open":
		if flags["cwd"] == "" || flags["path"] == "" {
			return fail("invalid_request")
		}
		// With no Space open for the Project, herdr opens that one as well.
		if _, found := st.Sources[flags["cwd"]]; !found {
			project, _, _ := st.addSpace(filepath.Base(flags["cwd"]))
			st.Sources[flags["cwd"]] = project
		}
		ws, tab, pane := st.addSpace(flags["label"])
		return ok(created(ws, tab, pane))
	case "worktree list":
		source := map[string]any{"repo_root": flags["cwd"]}
		if ws, found := st.Sources[flags["cwd"]]; found {
			source["source_workspace_id"] = ws
		}
		return ok(map[string]any{"type": "worktree_list", "source": source})
	case "workspace create":
		ws, tab, pane := st.addSpace(flags["label"])
		// herdr reports any Space opened at a checkout as that Project's.
		if _, found := st.Sources[flags["cwd"]]; !found && flags["cwd"] != "" {
			st.Sources[flags["cwd"]] = ws
		}
		return ok(created(ws, tab, pane))
	case "tab create":
		ws := flags["workspace"]
		if _, found := st.Spaces[ws]; !found {
			return fail("workspace_not_found")
		}
		tab, pane := st.addTab(ws, flags["label"])
		res := created(ws, tab, pane)
		delete(res, "workspace")
		return ok(res)
	case "workspace close":
		if _, found := st.Spaces[arg(0)]; !found {
			return fail("workspace_not_found")
		}
		st.closeSpace(arg(0))
		return ok(map[string]any{"type": "ok"})
	case "tab close":
		if _, found := st.Tabs[arg(0)]; !found {
			return fail("tab_not_found")
		}
		st.closeTab(arg(0))
		return ok(map[string]any{"type": "ok"})
	case "pane rename":
		p, found := st.Panes[arg(0)]
		if !found {
			return fail("pane_not_found")
		}
		p.Label = strings.Join(pos[1:], " ")
		return ok(map[string]any{"type": "pane_info", "pane": fakePaneJSON(arg(0), p)})
	case "pane get":
		p, found := st.Panes[arg(0)]
		if !found {
			return fail("pane_not_found")
		}
		return ok(map[string]any{"type": "pane_info", "pane": fakePaneJSON(arg(0), p)})
	case "pane list":
		ids := make([]string, 0, len(st.Panes))
		for id := range st.Panes {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		panes := []map[string]any{}
		for _, id := range ids {
			panes = append(panes, fakePaneJSON(id, st.Panes[id]))
		}
		return ok(map[string]any{"type": "pane_list", "panes": panes})
	case "pane report-agent":
		p, found := st.Panes[arg(0)]
		if !found {
			return fail("pane_not_found")
		}
		seq, _ := strconv.ParseInt(flags["seq"], 10, 64)
		if seq > p.Seq { // herdr drops a report that is not newer
			p.Agent, p.Status, p.Message, p.Seq = flags["agent"], flags["state"], flags["message"], seq
		}
		return ok(map[string]any{"type": "ok"})
	case "pane run":
		if _, found := st.Panes[arg(0)]; !found {
			return fail("pane_not_found")
		}
		// Like herdr, print nothing. Unless told not to, run the typed command
		// line to completion so the launch script records its exit.
		if _, err := os.Stat(filepath.Join(dir, "norun")); err != nil {
			cmd := exec.Command("sh", "-c", strings.Join(pos[1:], " "))
			cmd.Env = append(os.Environ(), fakeHerdrEnv+"=")
			_ = cmd.Run()
		}
		return 0
	}
	return fail("unknown_method")
}

// fakeHerdr is a test's handle on the fake's state directory.
type fakeHerdr struct {
	t   *testing.T
	dir string
}

// newFakeHerdr puts the fake herdr first on PATH for this test.
func newFakeHerdr(t *testing.T) *fakeHerdr {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	bin, dir := t.TempDir(), t.TempDir()
	// GORACE: a race-built binary otherwise sleeps a second on every clean exit.
	shim := fmt.Sprintf("#!/bin/sh\n%s=1 GORACE=atexit_sleep_ms=0 exec %s \"$@\"\n", fakeHerdrEnv, shellQuote(self))
	if err := os.WriteFile(filepath.Join(bin, "herdr"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write herdr shim: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeHerdrDirEnv, dir)
	// Belt and braces: even if the shim were bypassed, nothing here could
	// reach the live herdr session these tests may be running inside.
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(dir, "no-such.sock"))
	return &fakeHerdr{t: t, dir: dir}
}

func (f *fakeHerdr) state() *fakeState { return loadFakeState(f.dir) }

func (f *fakeHerdr) edit(fn func(*fakeState)) {
	st := f.state()
	fn(st)
	st.save(f.dir)
}

// fail makes `herdr <cmd> <sub>` fail with mode (an error code, "hang" or
// "garbage"); cmd "all" fails every command.
func (f *fakeHerdr) fail(cmd, mode string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "fail-"+strings.ReplaceAll(cmd, " ", "-")), []byte(mode), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// noRun makes `herdr pane run` type nothing, so a started run stays running.
func (f *fakeHerdr) noRun() {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "norun"), nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// calls returns the argv of every herdr invocation so far.
func (f *fakeHerdr) calls() [][]string {
	data, _ := os.ReadFile(filepath.Join(f.dir, "calls.log"))
	var out [][]string
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var argv []string
		if json.Unmarshal([]byte(line), &argv) == nil {
			out = append(out, argv)
		}
	}
	return out
}

func (f *fakeHerdr) called(prefix ...string) [][]string {
	var out [][]string
	for _, argv := range f.calls() {
		if len(argv) >= len(prefix) && strings.Join(argv[:len(prefix)], " ") == strings.Join(prefix, " ") {
			out = append(out, argv)
		}
	}
	return out
}

// herdrSpec writes a launch script running cmd and returns a StartSpec for a
// run in the Project's primary checkout.
func herdrSpec(t *testing.T, name, cmd string) *StartSpec {
	t.Helper()
	// A directory with a space in it proves the launch path is quoted for the
	// pane's shell.
	runDir := filepath.Join(t.TempDir(), "run dir")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script, err := WriteLaunchScript(&LaunchSpec{
		RunDir:     runDir,
		WorkDir:    runDir,
		Command:    cmd,
		OutputPath: filepath.Join(runDir, "output.log"),
		ExitPath:   filepath.Join(runDir, ExitCodeFile),
	})
	if err != nil {
		t.Fatalf("WriteLaunchScript: %v", err)
	}
	project := t.TempDir()
	return &StartSpec{
		Name:         name,
		WorkDir:      project,
		ProjectPath:  project,
		LaunchScript: script,
		RunDir:       runDir,
		Owner:        "proj-a",
		Label:        "task #1",
	}
}

func mustStatus(t *testing.T, h *Herdr, b Binding, runDir string) Status {
	t.Helper()
	st, err := h.Status(context.Background(), b, runDir)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return st
}

func TestHerdrWorktreeRunOwnsItsSpace(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.noRun()
	h := &Herdr{}
	ctx := context.Background()
	spec := herdrSpec(t, "autowatch-run-7--nightly", "true")
	spec.WorkDir = t.TempDir() // a worktree outside the Project directory

	binding, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if binding.Manager != "herdr" {
		t.Fatalf("manager = %q, want herdr", binding.Manager)
	}
	opens := fake.called("worktree", "open")
	want := []string{"worktree", "open", "--cwd", spec.ProjectPath, "--path", spec.WorkDir, "--label", spec.Name, "--no-focus"}
	if len(opens) != 1 || strings.Join(opens[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("worktree open calls = %v, want one %v", opens, want)
	}
	target, err := parseHerdrTarget(binding.Target)
	if err != nil {
		t.Fatalf("parse target: %v", err)
	}
	if target.Name != spec.Name || target.Owner != spec.Owner || target.Terminal == "" {
		t.Fatalf("target = %+v", target)
	}
	runs := fake.called("pane", "run")
	if len(runs) != 1 || runs[0][2] != target.Pane || runs[0][3] != shellQuote(spec.LaunchScript) {
		t.Fatalf("pane run calls = %v", runs)
	}

	if st := mustStatus(t, h, binding, spec.RunDir); st.State != StatusRunning {
		t.Fatalf("state = %d, want running", st.State)
	}
	found, ok, err := h.Find(ctx, spec.Name)
	if err != nil || !ok || found != binding {
		t.Fatalf("Find = %+v, %v, %v; want %+v", found, ok, err, binding)
	}
	if _, ok, err := h.Find(ctx, "autowatch-run-70--nightly"); err != nil || ok {
		t.Fatalf("Find of another run = %v, %v; want not found", ok, err)
	}
	if list, err := h.List(ctx, spec.Owner); err != nil || len(list) != 1 || list[0] != binding {
		t.Fatalf("List = %v, %v", list, err)
	}
	for _, owner := range []string{"", "proj-b"} {
		if list, err := h.List(ctx, owner); err != nil || len(list) != 0 {
			t.Fatalf("List(%q) = %v, %v; want none", owner, list, err)
		}
	}

	if err := h.Annotate(ctx, binding, DisplayWorking, "task started"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}
	if p := fake.state().Panes[target.Pane]; p.Agent != "autowatch" || p.Status != "working" || p.Message != "task started" {
		t.Fatalf("pane after Annotate = %+v", p)
	}
	// A later report must carry a higher --seq or herdr drops it.
	if err := h.Annotate(ctx, binding, DisplayFailed, "exit 3"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}
	if p := fake.state().Panes[target.Pane]; p.Status != "idle" || p.Message != "exit 3" {
		t.Fatalf("pane after final Annotate = %+v", p)
	}
	if err := h.Annotate(ctx, binding, DisplayState("bogus"), ""); err == nil {
		t.Fatal("Annotate accepted an unknown display state")
	}

	for i := range 2 { // Stop twice is clean
		if err := h.Stop(ctx, binding); err != nil {
			t.Fatalf("Stop #%d: %v", i+1, err)
		}
	}
	// The run's Space went with its last tab. The Project's Space, which
	// herdr opened alongside it, is not the run's and stays.
	st := fake.state()
	if _, open := st.Spaces[target.Workspace]; open {
		t.Fatal("the run's Space is still open after Stop")
	}
	if projectSpace := st.Sources[spec.ProjectPath]; projectSpace == "" || len(st.Spaces) != 1 {
		t.Fatalf("after Stop the fake holds %+v, want only the Project's Space", st)
	}
	if closes := fake.called("tab", "close"); len(closes) != 1 || closes[0][2] != target.Tab {
		t.Fatalf("tab close calls = %v", closes)
	}
	if st := mustStatus(t, h, binding, spec.RunDir); st.State != StatusLost {
		t.Fatalf("state after Stop = %d, want lost", st.State)
	}
	if _, ok, err := h.Find(ctx, spec.Name); err != nil || ok {
		t.Fatalf("Find after Stop = %v, %v; want not found", ok, err)
	}
	if err := h.Annotate(ctx, binding, DisplayDone, "late"); err != nil {
		t.Fatalf("Annotate on a gone run: %v", err)
	}
	for _, argv := range fake.calls() {
		if argv[0] == "server" || argv[0] == "session" {
			t.Fatalf("adapter touched the herdr server: %v", argv)
		}
		if argv[0] == "workspace" && argv[1] == "close" {
			t.Fatalf("adapter closed a whole Space: %v", argv)
		}
	}
}

func TestHerdrRunRecordsExitCode(t *testing.T) {
	for _, code := range []int{0, 3} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			fake := newFakeHerdr(t)
			h := &Herdr{}
			spec := herdrSpec(t, "autowatch-run-1--exit", "sh -c 'exit "+strconv.Itoa(code)+"'")
			binding, err := h.Start(context.Background(), spec)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			// The Project has no open Space, so the run got one of its own.
			if creates := fake.called("workspace", "create"); len(creates) != 1 {
				t.Fatalf("workspace create calls = %v", creates)
			}
			st := mustStatus(t, h, binding, spec.RunDir)
			if st.State != StatusExited || st.ExitCode == nil || *st.ExitCode != code {
				t.Fatalf("status = %+v, want exited %d", st, code)
			}
			// The pane outlives the script until Stop closes it.
			if len(fake.state().Panes) != 1 {
				t.Fatal("pane closed before Stop")
			}
			if err := h.Stop(context.Background(), binding); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if len(fake.state().Spaces) != 0 {
				t.Fatal("Space left behind after Stop")
			}
		})
	}
}

func TestHerdrPrimaryCheckoutRunIsATabInTheProjectSpace(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.noRun()
	h := &Herdr{}
	ctx := context.Background()
	spec := herdrSpec(t, "autowatch-run-2--lint", "true")
	var projectSpace, userPane string
	fake.edit(func(st *fakeState) {
		projectSpace, _, userPane = st.addSpace("my-project")
		st.Sources[spec.ProjectPath] = projectSpace
	})

	binding, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	target, _ := parseHerdrTarget(binding.Target)
	if target.Workspace != projectSpace {
		t.Fatalf("target = %+v, want a tab in %s", target, projectSpace)
	}
	if got := fake.state().Tabs[target.Tab].Label; got != spec.Name {
		t.Fatalf("tab label = %q, want the run name", got)
	}
	if st := mustStatus(t, h, binding, spec.RunDir); st.State != StatusRunning {
		t.Fatalf("state = %d, want running", st.State)
	}
	for range 2 {
		if err := h.Stop(ctx, binding); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}
	st := fake.state()
	if _, ok := st.Spaces[projectSpace]; !ok {
		t.Fatal("Stop closed the Project's Space")
	}
	if _, ok := st.Panes[userPane]; !ok {
		t.Fatal("Stop closed a pane the run did not create")
	}
	if _, ok := st.Tabs[target.Tab]; ok {
		t.Fatal("run's tab still open after Stop")
	}
	if n := len(fake.called("workspace", "close")); n != 0 {
		t.Fatalf("workspace close called %d times", n)
	}
}

// Two runs in the Project's primary checkout with no Project Space open: herdr
// reports the Space the first run was given as the Project's, so the second
// run becomes a tab in it. Stopping the first must not take the second with it.
func TestHerdrStopLeavesASpaceAnotherRunSharesAlone(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.noRun()
	h := &Herdr{}
	ctx := context.Background()
	specA := herdrSpec(t, "autowatch-run-1--a", "true")
	specB := herdrSpec(t, "autowatch-run-2--b", "true")
	specB.ProjectPath, specB.WorkDir = specA.ProjectPath, specA.WorkDir

	a, err := h.Start(ctx, specA)
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}
	b, err := h.Start(ctx, specB)
	if err != nil {
		t.Fatalf("Start B: %v", err)
	}
	ta, _ := parseHerdrTarget(a.Target)
	tb, _ := parseHerdrTarget(b.Target)
	if ta.Workspace != tb.Workspace || ta.Tab == tb.Tab {
		t.Fatalf("A = %+v, B = %+v; want two tabs in one Space", ta, tb)
	}

	if err := h.Stop(ctx, a); err != nil {
		t.Fatalf("Stop A: %v", err)
	}
	if st := mustStatus(t, h, b, specB.RunDir); st.State != StatusRunning {
		t.Fatalf("B after Stop A: state = %d, want running", st.State)
	}
	if st := mustStatus(t, h, a, specA.RunDir); st.State != StatusLost {
		t.Fatalf("A after its Stop: state = %d, want lost", st.State)
	}
	if _, open := fake.state().Spaces[tb.Workspace]; !open {
		t.Fatal("Stop A closed the Space B runs in")
	}
	// B is now the last tab: its Stop takes the Space with it.
	if err := h.Stop(ctx, b); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
	if st := fake.state(); len(st.Spaces) != 0 || len(st.Panes) != 0 {
		t.Fatalf("after both Stops the fake still holds %+v", st)
	}
	if n := len(fake.called("workspace", "close")); n != 0 {
		t.Fatalf("workspace close called %d times", n)
	}
}

// A person (or anything else) renaming the run's pane must not make a live
// run look lost: the label is only how Find and List discover runs.
func TestHerdrRenamedPaneIsStillTheRun(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.noRun()
	h := &Herdr{}
	ctx := context.Background()
	spec := herdrSpec(t, "autowatch-run-3--x", "true")
	binding, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	target, _ := parseHerdrTarget(binding.Target)
	fake.edit(func(st *fakeState) { st.Panes[target.Pane].Label = "notes" })

	if st := mustStatus(t, h, binding, spec.RunDir); st.State != StatusRunning {
		t.Fatalf("state after a rename = %d, want running", st.State)
	}
	if _, ok, err := h.Find(ctx, spec.Name); err != nil || ok {
		t.Fatalf("Find after a rename = %v, %v; want not found", ok, err)
	}
	if err := h.Annotate(ctx, binding, DisplayWorking, "x"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}
	if fake.state().Panes[target.Pane].Status != "working" {
		t.Fatal("Annotate did not reach the renamed pane")
	}
	if err := h.Stop(ctx, binding); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(fake.state().Panes) != 0 {
		t.Fatal("Stop left the renamed pane open")
	}
}

// A pane id that herdr now gives to a different terminal is not the run's:
// nothing is closed or reported, and Status is an error rather than lost, so
// the caller neither fails the run as lost nor dispatches it again.
func TestHerdrNeverActsOnAPaneItDidNotCreate(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.noRun()
	h := &Herdr{}
	ctx := context.Background()
	spec := herdrSpec(t, "autowatch-run-3--x", "true")
	binding, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	target, _ := parseHerdrTarget(binding.Target)
	// The same pane id now names another terminal, which even carries the
	// run's label.
	fake.edit(func(st *fakeState) { st.Panes[target.Pane].Terminal = "term_someone_else" })

	if st, err := h.Status(ctx, binding, spec.RunDir); !errors.Is(err, errHerdrNotOurPane) {
		t.Fatalf("Status = %+v, %v; want errHerdrNotOurPane", st, err)
	}
	if err := h.Stop(ctx, binding); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := h.Annotate(ctx, binding, DisplayWorking, "x"); !errors.Is(err, errHerdrNotOurPane) {
		t.Fatalf("Annotate error = %v, want errHerdrNotOurPane", err)
	}
	if n := len(fake.called("workspace", "close")) + len(fake.called("tab", "close")) + len(fake.called("pane", "report-agent")); n != 0 {
		t.Fatalf("adapter acted on a pane it did not create (%d calls)", n)
	}
	if len(fake.state().Panes) != 1 {
		t.Fatal("the foreign pane was closed")
	}
}

func TestHerdrStatus(t *testing.T) {
	binding := herdrTarget{Workspace: "w1", Tab: "w1:t1", Pane: "w1:p1", Terminal: "term_1", Owner: "o", Name: "n"}.binding("herdr")

	t.Run("no server is lost", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.fail("all", herdrServerNotRunning)
		h := &Herdr{}
		if st := mustStatus(t, h, binding, t.TempDir()); st.State != StatusLost {
			t.Fatalf("state = %d, want lost", st.State)
		}
		if err := h.Stop(context.Background(), binding); err != nil {
			t.Fatalf("Stop with no server: %v", err)
		}
		if _, ok, err := h.Find(context.Background(), "n"); err != nil || ok {
			t.Fatalf("Find with no server = %v, %v", ok, err)
		}
		if list, err := h.List(context.Background(), "o"); err != nil || len(list) != 0 {
			t.Fatalf("List with no server = %v, %v", list, err)
		}
	})
	t.Run("closed pane is lost", func(t *testing.T) {
		newFakeHerdr(t)
		if st := mustStatus(t, &Herdr{}, binding, t.TempDir()); st.State != StatusLost {
			t.Fatalf("state = %d, want lost", st.State)
		}
	})
	t.Run("a recorded exit needs no herdr", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.fail("all", "garbage")
		runDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(runDir, ExitCodeFile), []byte("4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		st := mustStatus(t, &Herdr{}, binding, runDir)
		if st.State != StatusExited || st.ExitCode == nil || *st.ExitCode != 4 {
			t.Fatalf("status = %+v", st)
		}
		if n := len(fake.calls()); n != 0 {
			t.Fatalf("herdr called %d times for an exited run", n)
		}
	})
	for _, mode := range []string{"garbage", "internal_error"} {
		t.Run("a failed query ("+mode+") is an error, not lost", func(t *testing.T) {
			fake := newFakeHerdr(t)
			fake.fail("pane get", mode)
			if st, err := (&Herdr{}).Status(context.Background(), binding, t.TempDir()); err == nil {
				t.Fatalf("Status = %+v, want an error", st)
			}
		})
	}
	t.Run("herdr missing is an error, not lost", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if st, err := (&Herdr{}).Status(context.Background(), binding, t.TempDir()); err == nil {
			t.Fatalf("Status = %+v, want an error", st)
		}
	})
	t.Run("malformed target is an error", func(t *testing.T) {
		newFakeHerdr(t)
		if _, err := (&Herdr{}).Status(context.Background(), Binding{Manager: "herdr", Target: "autowatch-run-1--x"}, t.TempDir()); err == nil {
			t.Fatal("Status accepted a target with no herdr ids")
		}
	})
}

// A hung herdr must cost one timeout, not stall the caller.
func TestHerdrCallsAreBoundedByTheTimeout(t *testing.T) {
	fake := newFakeHerdr(t)
	fake.fail("all", "hang")
	h := &Herdr{Timeout: 200 * time.Millisecond}
	ctx := context.Background()
	binding := herdrTarget{Workspace: "w1", Tab: "w1:t1", Pane: "w1:p1", Terminal: "term_1", Owner: "o", Name: "n"}.binding("herdr")

	started := time.Now()
	if _, err := h.Status(ctx, binding, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Status error = %v, want a deadline error", err)
	}
	if err := h.Stop(ctx, binding); err == nil {
		t.Fatal("Stop on a hung herdr reported success")
	}
	if _, _, err := h.Find(ctx, "n"); err == nil {
		t.Fatal("Find on a hung herdr reported success")
	}
	b, err := h.Start(ctx, herdrSpec(t, "autowatch-run-9--hang", "true"))
	if err == nil || errors.Is(err, ErrStartUncertain) || b != (Binding{}) {
		t.Fatalf("Start on a hung herdr = %+v, %v; want a confirmed failure", b, err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("four calls against a hung herdr took %s", elapsed)
	}
}

func TestHerdrStartFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("herdr not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		b, err := (&Herdr{}).Start(ctx, herdrSpec(t, "autowatch-run-1--a", "true"))
		if err == nil || b != (Binding{}) || !strings.Contains(err.Error(), "install herdr") {
			t.Fatalf("Start = %+v, %v; want a failure telling the user to install herdr", b, err)
		}
	})
	t.Run("no server", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.fail("all", herdrServerNotRunning)
		for _, worktree := range []bool{false, true} {
			spec := herdrSpec(t, "autowatch-run-1--a", "true")
			if worktree {
				spec.WorkDir = t.TempDir()
			}
			b, err := (&Herdr{}).Start(ctx, spec)
			if err == nil || errors.Is(err, ErrStartUncertain) || b != (Binding{}) || !strings.Contains(err.Error(), "start herdr") {
				t.Fatalf("Start(worktree=%v) = %+v, %v; want a failure telling the user to start herdr", worktree, b, err)
			}
		}
	})
	t.Run("the Project's Space cannot be opened", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.fail("worktree open", "not_git_worktree")
		spec := herdrSpec(t, "autowatch-run-1--a", "true")
		spec.WorkDir = t.TempDir()
		b, err := (&Herdr{}).Start(ctx, spec)
		if err == nil || b != (Binding{}) || !strings.Contains(err.Error(), "not_git_worktree") {
			t.Fatalf("Start = %+v, %v", b, err)
		}
		if len(fake.state().Spaces) != 0 {
			t.Fatal("a Space was left behind")
		}
	})
	for _, step := range []string{"pane rename", "pane run"} {
		t.Run(step+" fails: the new Space is closed", func(t *testing.T) {
			fake := newFakeHerdr(t)
			fake.fail(step, "internal_error")
			b, err := (&Herdr{}).Start(ctx, herdrSpec(t, "autowatch-run-1--a", "true"))
			if err == nil || errors.Is(err, ErrStartUncertain) || b != (Binding{}) {
				t.Fatalf("Start = %+v, %v; want a confirmed failure", b, err)
			}
			if st := fake.state(); len(st.Spaces) != 0 || len(st.Panes) != 0 {
				t.Fatalf("Start left %+v behind", st)
			}
		})
	}
	t.Run("pane run fails and the close cannot be confirmed", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.fail("pane run", "internal_error")
		fake.fail("tab close", "internal_error")
		b, err := (&Herdr{}).Start(ctx, herdrSpec(t, "autowatch-run-1--a", "true"))
		if !errors.Is(err, ErrStartUncertain) {
			t.Fatalf("Start error = %v, want ErrStartUncertain", err)
		}
		if _, perr := parseHerdrTarget(b.Target); perr != nil || b.Manager != "herdr" {
			t.Fatalf("uncertain Start returned binding %+v (%v)", b, perr)
		}
	})
	t.Run("the Project's Space closes before the tab is created", func(t *testing.T) {
		fake := newFakeHerdr(t)
		fake.noRun()
		spec := herdrSpec(t, "autowatch-run-1--a", "true")
		fake.edit(func(st *fakeState) { st.Sources[spec.ProjectPath] = "w-gone" })
		b, err := (&Herdr{}).Start(ctx, spec)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if n := len(fake.called("workspace", "create")); n != 1 {
			t.Fatalf("workspace create called %d times, want a Space of its own", n)
		}
		if target, _ := parseHerdrTarget(b.Target); target.Workspace == "w-gone" {
			t.Fatalf("target = %+v, still in the closed Space", target)
		}
	})
	t.Run("missing name", func(t *testing.T) {
		fake := newFakeHerdr(t)
		if _, err := (&Herdr{}).Start(ctx, &StartSpec{LaunchScript: "/x"}); err == nil {
			t.Fatal("Start accepted an empty name")
		}
		if n := len(fake.calls()); n != 0 {
			t.Fatalf("herdr called %d times for an invalid spec", n)
		}
	})
}

func TestHerdrTargetRoundTrip(t *testing.T) {
	for _, in := range []herdrTarget{
		{Workspace: "w27", Tab: "w27:t1", Pane: "w27:p1", Terminal: "term_662eaf7d431fa3d", Owner: "auto-stack", Name: "autowatch-run-12--nightly"},
		{Workspace: "w1", Tab: "w1:t2", Pane: "w1:p2", Terminal: "term_2", Owner: "odd, owner=x:y", Name: "name with, =:% chars"},
		// The Owner auto-watch passes: <project id>@<instance id>.
		{Workspace: "w3", Tab: "w3:t1", Pane: "w3:p1", Terminal: "term_3", Owner: "auto-stack@0123456789abcdef", Name: "autowatch-run-7--review"},
		{Workspace: "w1", Tab: "w1:t2", Pane: "w1:p2", Terminal: "term_2", Name: "no-owner"},
	} {
		got, err := parseHerdrTarget(in.encode())
		if err != nil || got != in {
			t.Fatalf("round trip of %+v = %+v, %v", in, got, err)
		}
		fromPane, ok := targetFromPane(&herdrPane{PaneID: in.Pane, TabID: in.Tab, WorkspaceID: in.Workspace, TerminalID: in.Terminal, Label: in.tag()})
		if !ok || fromPane != in {
			t.Fatalf("tag round trip of %+v = %+v, %v", in, fromPane, ok)
		}
	}
	for _, bad := range []string{"", "autowatch-run-1--x", "ws=w1,tab=t,pane=p,owner=,name=n", "ws=w1,tab=t,pane=p,term=x,owner=,name="} {
		if _, err := parseHerdrTarget(bad); err == nil {
			t.Fatalf("parseHerdrTarget(%q) succeeded", bad)
		}
	}
	for _, label := range []string{"", "notes", "autowatch", "autowatch:o", "autowatch:o:n:extra", "other:o:n"} {
		if _, ok := targetFromPane(&herdrPane{PaneID: "p", TabID: "t", WorkspaceID: "w", TerminalID: "x", Label: label}); ok {
			t.Fatalf("pane label %q was taken for an ownership tag", label)
		}
	}
}

func TestHerdrSeqIsStrictlyIncreasing(t *testing.T) {
	last := nextHerdrSeq()
	for range 1000 {
		next := nextHerdrSeq()
		if next <= last {
			t.Fatalf("seq went %d -> %d", last, next)
		}
		last = next
	}
}

// TestHerdrRealCLI drives the adapter against the real herdr CLI and whatever
// herdr server the environment selects. It is off unless
// AUTOWATCH_HERDR_E2E=1. It never starts or stops a server: it creates one
// uniquely labelled Space of its own and closes only that Space.
func TestHerdrRealCLI(t *testing.T) {
	if os.Getenv("AUTOWATCH_HERDR_E2E") != "1" {
		t.Skip("set AUTOWATCH_HERDR_E2E=1 to run against the real herdr CLI (needs a running herdr server)")
	}
	if _, err := exec.LookPath("herdr"); err != nil {
		t.Skip("herdr not installed")
	}
	h := &Herdr{}
	ctx := context.Background()
	name := fmt.Sprintf("autowatch-e2e-%d-%d", os.Getpid(), time.Now().UnixNano())
	spec := herdrSpec(t, name, "sh -c 'sleep 2; exit 3'")
	spec.Owner = name // an owner no other run has
	// Not a git checkout, so the run gets a Space of its own.

	binding, err := h.Start(ctx, spec)
	if err != nil && !errors.Is(err, ErrStartUncertain) {
		t.Fatalf("Start: %v", err)
	}
	// Close only the Space this test created; Stop refuses anything else.
	t.Cleanup(func() {
		if stopErr := h.Stop(context.Background(), binding); stopErr != nil {
			t.Errorf("cleanup Stop: %v (close Space %q by hand)", stopErr, name)
		}
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if st := mustStatus(t, h, binding, spec.RunDir); st.State != StatusRunning {
		t.Fatalf("state right after Start = %d, want running", st.State)
	}
	if found, ok, err := h.Find(ctx, name); err != nil || !ok || found != binding {
		t.Fatalf("Find = %+v, %v, %v; want %+v", found, ok, err, binding)
	}
	if list, err := h.List(ctx, name); err != nil || len(list) != 1 || list[0] != binding {
		t.Fatalf("List = %v, %v", list, err)
	}
	if err := h.Annotate(ctx, binding, DisplayWorking, "e2e running"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for {
		st := mustStatus(t, h, binding, spec.RunDir)
		if st.State == StatusExited {
			if st.ExitCode == nil || *st.ExitCode != 3 {
				t.Fatalf("exit code = %v, want 3", st.ExitCode)
			}
			break
		}
		if st.State == StatusLost || time.Now().After(deadline) {
			t.Fatalf("run did not exit: state %d", st.State)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := h.Annotate(ctx, binding, DisplayFailed, "exit 3"); err != nil {
		t.Fatalf("Annotate: %v", err)
	}
	for i := range 2 {
		if err := h.Stop(ctx, binding); err != nil {
			t.Fatalf("Stop #%d: %v", i+1, err)
		}
	}
	if _, ok, err := h.Find(ctx, name); err != nil || ok {
		t.Fatalf("Find after Stop = %v, %v; want not found", ok, err)
	}
	// No exit file in an empty run dir and no pane: lost, not an error.
	if st := mustStatus(t, h, binding, t.TempDir()); st.State != StatusLost {
		t.Fatalf("state of a closed pane = %d, want lost", st.State)
	}
}

// TestHerdrRealCLISharedSpace checks, against the real herdr CLI, the two
// behaviours a fake cannot settle: that herdr puts a second primary-checkout
// run in the Space the first one was given, and that neither a renamed pane
// nor herdr's own agent detection makes a live run look lost. Off unless
// AUTOWATCH_HERDR_E2E=1. It creates Spaces only for a scratch git repo of its
// own and closes only the tabs it created.
func TestHerdrRealCLISharedSpace(t *testing.T) {
	if os.Getenv("AUTOWATCH_HERDR_E2E") != "1" {
		t.Skip("set AUTOWATCH_HERDR_E2E=1 to run against the real herdr CLI (needs a running herdr server)")
	}
	for _, bin := range []string{"herdr", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	h := &Herdr{}
	ctx := context.Background()
	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.email=e2e@example.com", "-c", "user.name=e2e", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	// A process herdr detects as an agent, without calling the real one.
	stubDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stubDir, "claude"), []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	unique := fmt.Sprintf("autowatch-e2e-%d-%d", os.Getpid(), time.Now().UnixNano())
	start := func(suffix, cmd string) (Binding, *StartSpec) {
		t.Helper()
		spec := herdrSpec(t, unique+"-"+suffix, cmd)
		spec.ProjectPath, spec.WorkDir, spec.Owner = repo, repo, unique
		binding, err := h.Start(ctx, spec)
		if err != nil && !errors.Is(err, ErrStartUncertain) {
			t.Fatalf("Start %s: %v", suffix, err)
		}
		t.Cleanup(func() {
			if stopErr := h.Stop(context.Background(), binding); stopErr != nil {
				t.Errorf("cleanup Stop %s: %v (close the tab labelled %q by hand)", suffix, stopErr, spec.Name)
			}
		})
		if err != nil {
			t.Fatalf("Start %s: %v", suffix, err)
		}
		return binding, spec
	}

	a, specA := start("a", "sleep 60")
	b, specB := start("b", shellQuote(filepath.Join(stubDir, "claude"))+" -p hi")
	ta, _ := parseHerdrTarget(a.Target)
	tb, _ := parseHerdrTarget(b.Target)
	if ta.Workspace != tb.Workspace || ta.Tab == tb.Tab {
		t.Fatalf("A = %+v, B = %+v; herdr 0.9.0 puts B in a tab of the Space A was given", ta, tb)
	}

	// Give herdr time to detect the agent in B's pane, then confirm it left
	// the label and the terminal id alone.
	deadline := time.Now().Add(15 * time.Second)
	for {
		out, err := exec.Command("herdr", "pane", "get", tb.Pane).Output()
		if err != nil {
			t.Fatalf("herdr pane get: %v", err)
		}
		var got struct {
			Result struct {
				Pane struct {
					Agent      string `json:"agent"`
					Label      string `json:"label"`
					TerminalID string `json:"terminal_id"`
				} `json:"pane"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("herdr pane get: %v: %s", err, out)
		}
		if p := got.Result.Pane; p.Agent == "claude" {
			if p.Label != tb.tag() || p.TerminalID != tb.Terminal {
				t.Fatalf("after agent detection the pane has label %q and terminal %q, want %q and %q", p.Label, p.TerminalID, tb.tag(), tb.Terminal)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("herdr never detected the claude-named process")
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err := h.Annotate(ctx, b, DisplayWorking, "e2e"); err != nil {
		t.Fatalf("Annotate B: %v", err)
	}
	if found, ok, err := h.Find(ctx, specB.Name); err != nil || !ok || found != b {
		t.Fatalf("Find B after detection and Annotate = %+v, %v, %v; want %+v", found, ok, err, b)
	}

	// A person renames B's pane: still the run.
	if err := h.cliPaneRename(ctx, tb.Pane, "renamed by a person"); err != nil {
		t.Fatalf("rename B's pane: %v", err)
	}
	if st := mustStatus(t, h, b, specB.RunDir); st.State != StatusRunning {
		t.Fatalf("B after its pane was renamed: state = %d, want running", st.State)
	}

	// Stopping A leaves the Space, and B in it.
	if err := h.Stop(ctx, a); err != nil {
		t.Fatalf("Stop A: %v", err)
	}
	if st := mustStatus(t, h, a, specA.RunDir); st.State != StatusLost {
		t.Fatalf("A after its Stop: state = %d, want lost", st.State)
	}
	if st := mustStatus(t, h, b, specB.RunDir); st.State != StatusRunning {
		t.Fatalf("B after Stop A: state = %d, want running", st.State)
	}

	// B is the last tab: stopping it closes the Space the test created.
	if err := h.Stop(ctx, b); err != nil {
		t.Fatalf("Stop B: %v", err)
	}
	if st := mustStatus(t, h, b, specB.RunDir); st.State != StatusLost {
		t.Fatalf("B after its Stop: state = %d, want lost", st.State)
	}
	if source, err := h.cliWorktreeSource(ctx, repo); err != nil || source != "" {
		t.Fatalf("after both Stops herdr still reports Space %q for the scratch repo (%v)", source, err)
	}
}
