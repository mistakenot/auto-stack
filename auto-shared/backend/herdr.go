package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// defaultHerdrTimeout bounds every herdr CLI invocation, so a hung herdr turns
// into an error the daemon can see rather than a stalled tick.
const defaultHerdrTimeout = 10 * time.Second

// HerdrMinVersion is the oldest herdr release whose CLI this adapter was
// verified against.
const HerdrMinVersion = "0.9.0"

// herdrAgent is the source and agent label Annotate reports under. While a
// pane is claimed this way herdr does not detect claude or its Session id in
// it, which is fine: the caller assigns the Session id itself.
const herdrAgent = "autowatch"

// herdrTagPrefix starts the pane label of every pane this adapter created.
const herdrTagPrefix = "autowatch"

// Herdr is the herdr execution adapter. A run is a pane the adapter creates by
// shelling out to the `herdr` CLI (>= HerdrMinVersion): a run in a git
// worktree gets its own Space, opened under its Project with `herdr worktree
// open`; a run in the Project's primary checkout gets a tab in the Project's
// open Space, or a Space of its own when the Project has none. The launch
// script is then typed into the pane with `herdr pane run`.
//
// A run is identified by the terminal id herdr gave its pane, which nothing
// can change. Status, Stop and Annotate act on a pane only while it still has
// the terminal id of the Binding they were given, so the adapter never closes
// or reports on a pane it did not create, even if herdr hands the pane id to
// something else. Stop only ever closes the run's own tab; herdr closes a
// Space when its last tab closes, so a Space the run was given goes away with
// it unless something else has moved in.
//
// Start also sets the pane's label to a tag carrying the run name and owner.
// The tag is only how Find and List discover runs: a person who renames the
// pane hides the run from them but does not change what Status reports.
//
// The adapter never starts or stops a herdr server and never removes a git
// worktree. It talks to whichever server the process environment selects (the
// default socket when no HERDR_* variable is set, as under systemd).
//
// Every herdr invocation lives in this file: one typed function per command
// (the cli* methods), each parsing herdr's JSON envelope. That is the whole
// CLI surface the adapter depends on.
type Herdr struct {
	// Timeout overrides the per-call herdr timeout. Zero uses
	// defaultHerdrTimeout. Start's create-tag-run sequence shares one such
	// budget, and its cleanup gets a fresh one.
	Timeout time.Duration
}

func (h *Herdr) timeout() time.Duration {
	if h.Timeout > 0 {
		return h.Timeout
	}
	return defaultHerdrTimeout
}

// Name is the registry key for the herdr adapter.
func (h *Herdr) Name() string { return "herdr" }

// herdrTarget is what a herdr Binding.Target encodes: the ids herdr assigned,
// the terminal id that identifies the run's pane, and the run name and owner
// that make up the pane's discovery tag.
type herdrTarget struct {
	Workspace string
	Tab       string
	Pane      string
	Terminal  string
	Owner     string
	Name      string
}

// encode renders the target as an opaque Binding.Target string. Owner and name
// are query-escaped, so the comma-separated fields cannot be confused.
func (t herdrTarget) encode() string {
	return fmt.Sprintf("ws=%s,tab=%s,pane=%s,term=%s,owner=%s,name=%s",
		t.Workspace, t.Tab, t.Pane, t.Terminal, url.QueryEscape(t.Owner), url.QueryEscape(t.Name))
}

// tag is the pane label Find and List discover the run by.
func (t herdrTarget) tag() string {
	return strings.Join([]string{herdrTagPrefix, url.QueryEscape(t.Owner), url.QueryEscape(t.Name)}, ":")
}

func (t herdrTarget) binding(manager string) Binding {
	return Binding{Manager: manager, Target: t.encode()}
}

// valid reports whether every id is usable and the run is named.
func (t herdrTarget) valid() bool {
	return validHerdrID(t.Workspace) && validHerdrID(t.Tab) && validHerdrID(t.Pane) && validHerdrID(t.Terminal) && t.Name != ""
}

// validHerdrID reports whether a herdr id can be carried in a Target.
func validHerdrID(id string) bool {
	return id != "" && !strings.ContainsAny(id, ",= \t\n")
}

func parseHerdrTarget(target string) (herdrTarget, error) {
	bad := fmt.Errorf("malformed herdr binding target %q", target)
	fields := map[string]string{}
	for part := range strings.SplitSeq(target, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return herdrTarget{}, bad
		}
		fields[k] = v
	}
	t := herdrTarget{Workspace: fields["ws"], Tab: fields["tab"], Pane: fields["pane"], Terminal: fields["term"]}
	var err error
	if t.Owner, err = url.QueryUnescape(fields["owner"]); err != nil {
		return herdrTarget{}, bad
	}
	if t.Name, err = url.QueryUnescape(fields["name"]); err != nil {
		return herdrTarget{}, bad
	}
	if !t.valid() {
		return herdrTarget{}, bad
	}
	return t, nil
}

// targetFromPane rebuilds a run's target from a pane carrying a discovery tag.
// The bool is false for any pane this adapter did not tag.
func targetFromPane(p *herdrPane) (herdrTarget, bool) {
	parts := strings.Split(p.Label, ":")
	if len(parts) != 3 || parts[0] != herdrTagPrefix {
		return herdrTarget{}, false
	}
	owner, err1 := url.QueryUnescape(parts[1])
	name, err2 := url.QueryUnescape(parts[2])
	if err1 != nil || err2 != nil {
		return herdrTarget{}, false
	}
	t := herdrTarget{
		Workspace: p.WorkspaceID, Tab: p.TabID, Pane: p.PaneID, Terminal: p.TerminalID,
		Owner: owner, Name: name,
	}
	return t, t.valid()
}

// Start creates the run's pane, tags it, and types the launch script into it.
// The Space or tab is labelled with spec.Name and never takes focus.
//
// `herdr pane run` returns at once: the command is typed into the pane's
// interactive shell, after that shell's rc files. Start therefore cannot
// confirm the script began; a run whose shell never reaches a prompt stays
// running with no exit recorded until the caller's deadline reaps it.
//
// On a failure after the pane exists Start closes what it created and returns
// a confirmed error; only if the script may have been typed and that close
// cannot be confirmed does it return the Binding with ErrStartUncertain.
func (h *Herdr) Start(ctx context.Context, spec *StartSpec) (Binding, error) {
	if strings.TrimSpace(spec.Name) == "" || strings.TrimSpace(spec.LaunchScript) == "" {
		return Binding{}, errors.New("start herdr run: name and launch script are required")
	}
	// One budget for the whole create-tag-run sequence: a healthy herdr
	// answers each call in milliseconds, and a hung one must not multiply the
	// stall by the number of calls.
	sctx, cancel := context.WithTimeout(ctx, h.timeout())
	defer cancel()

	created, err := h.createPane(sctx, spec)
	if err != nil {
		return Binding{}, fmt.Errorf("start herdr run %s: %w", spec.Name, herdrHint(err))
	}
	target := herdrTarget{
		Workspace: created.WorkspaceID, Tab: created.TabID, Pane: created.PaneID, Terminal: created.TerminalID,
		Owner: spec.Owner, Name: spec.Name,
	}
	if !target.valid() {
		// No command was launched. Close the new tab if herdr named one.
		if validHerdrID(target.Tab) {
			_ = h.closeTab(context.WithoutCancel(ctx), target.Tab)
		}
		return Binding{}, fmt.Errorf("start herdr run %s: herdr returned unusable ids (workspace %q, tab %q, pane %q, terminal %q); check `herdr status` is >= %s",
			spec.Name, target.Workspace, target.Tab, target.Pane, target.Terminal, HerdrMinVersion)
	}

	launched := false
	startErr := h.cliPaneRename(sctx, target.Pane, target.tag())
	if startErr == nil {
		launched = true
		startErr = h.cliPaneRun(sctx, target.Pane, shellQuote(spec.LaunchScript))
	}
	if startErr == nil {
		return target.binding(h.Name()), nil
	}
	startErr = fmt.Errorf("start herdr run %s: %w", spec.Name, herdrHint(startErr))
	// Close the tab that was just created, with a fresh budget. Its id came
	// from herdr's own answer to this Start, so this cannot touch anyone
	// else's.
	if closeErr := h.closeTab(context.WithoutCancel(ctx), target.Tab); closeErr != nil && launched {
		// The script may have been typed and its pane may still be live.
		return target.binding(h.Name()), fmt.Errorf("%w: %w", ErrStartUncertain, startErr)
	}
	return Binding{}, startErr
}

// createPane makes the pane a run executes in.
func (h *Herdr) createPane(ctx context.Context, spec *StartSpec) (herdrCreated, error) {
	project := spec.ProjectPath
	if project == "" {
		project = spec.WorkDir
	}
	if spec.WorkDir != "" && filepath.Clean(spec.WorkDir) != filepath.Clean(project) {
		// A worktree of the Project: its own Space, nested under the Project.
		return h.cliWorktreeOpen(ctx, project, spec.WorkDir, spec.Name)
	}
	// The Project's primary checkout: a tab in the Project's open Space. That
	// Space may be one an earlier run was given (herdr reports any Space
	// opened at the checkout as the Project's), which is why Stop never
	// closes a Space.
	source, err := h.cliWorktreeSource(ctx, project)
	var herr *herdrError
	if err != nil && (!errors.As(err, &herr) || herr.Code == herdrServerNotRunning) {
		// herdr did not answer (missing, hung, no server): fail rather than
		// guess. A herdr that answered with any other error code has no Space
		// for this path (for example it is not a git work tree).
		return herdrCreated{}, err
	}
	if err == nil && source != "" {
		created, err := h.cliTabCreate(ctx, source, project, spec.Name)
		if err == nil || !errors.As(err, &herr) || herr.Code != herdrWorkspaceNotFound {
			return created, err
		}
		// The Space closed between the two calls: fall through.
	}
	return h.cliWorkspaceCreate(ctx, project, spec.Name)
}

// Status reports the run's liveness: the exit-code file first, then whether
// herdr still holds the run's pane. A missing pane and a stopped server (which
// has no panes) are lost. A pane id that now names a different terminal is
// returned as an error, as is any other failed query: callers treat an error
// as "leave the run alone", so the run is neither failed as lost nor
// dispatched again, and its deadline decides.
//
// The pane's interactive shell outlives the launch script, so a pane that is
// still there with no exit recorded is reported running: herdr cannot tell a
// wrapper that was killed before it recorded an exit from one still at work.
func (h *Herdr) Status(ctx context.Context, binding Binding, runDir string) (Status, error) {
	code, exited, err := ReadExit(runDir)
	if err != nil {
		return Status{}, err
	}
	if exited {
		return Status{State: StatusExited, ExitCode: code}, nil
	}
	target, err := parseHerdrTarget(binding.Target)
	if err != nil {
		return Status{}, err
	}
	_, held, err := h.heldPane(ctx, target)
	if err != nil {
		return Status{}, err
	}
	if held {
		return Status{State: StatusRunning}, nil
	}
	// The script may have recorded its exit just before the pane was closed.
	code, exited, err = ReadExit(runDir)
	if err != nil {
		return Status{}, err
	}
	if exited {
		return Status{State: StatusExited, ExitCode: code}, nil
	}
	return Status{State: StatusLost}, nil
}

// Probe implements Prober. Status never changes herdr, so it is the probe.
func (h *Herdr) Probe(ctx context.Context, binding Binding, runDir string) (Status, error) {
	return h.Status(ctx, binding, runDir)
}

// Stop closes the run's tab, and nothing else. herdr closes a Space when its
// last tab closes, so a Space that holds only this run goes with it, while a
// Space that another run or a person also has a tab in stays. A run that is
// already gone is a clean no-op, and so is one whose pane id now names a
// different terminal: there is nothing of this run left that Stop could
// address, and it must not close what it did not create. Stop never removes
// the git worktree and never stops a herdr server.
func (h *Herdr) Stop(ctx context.Context, binding Binding) error {
	target, err := parseHerdrTarget(binding.Target)
	if err != nil {
		return err
	}
	pane, held, err := h.heldPane(ctx, target)
	if errors.Is(err, errHerdrNotOurPane) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stop herdr run %s: %w", target.Name, err)
	}
	if !held {
		return nil
	}
	// Close by the tab herdr reports for the run's pane right now.
	if err := h.closeTab(ctx, pane.TabID); err != nil {
		return fmt.Errorf("stop herdr run %s: %w", target.Name, err)
	}
	return nil
}

// Find returns the run started under name, matched on the pane ownership tag.
func (h *Herdr) Find(ctx context.Context, name string) (Binding, bool, error) {
	targets, err := h.tagged(ctx)
	if err != nil {
		return Binding{}, false, err
	}
	for _, t := range targets {
		if t.Name == name {
			return t.binding(h.Name()), true, nil
		}
	}
	return Binding{}, false, nil
}

// List returns the runs whose ownership tag names owner. An empty owner
// matches nothing.
func (h *Herdr) List(ctx context.Context, owner string) ([]Binding, error) {
	if owner == "" {
		return nil, nil
	}
	targets, err := h.tagged(ctx)
	if err != nil {
		return nil, err
	}
	var out []Binding
	for _, t := range targets {
		if t.Owner == owner {
			out = append(out, t.binding(h.Name()))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out, nil
}

// herdrSeq hands out strictly increasing report sequence numbers. herdr drops
// a report whose --seq is not greater than the last one it saw for the pane,
// so the clock (which survives a restart of this process) is the base.
var herdrSeq atomic.Int64

func nextHerdrSeq() int64 {
	for {
		last := herdrSeq.Load()
		next := max(time.Now().UnixMilli(), last+1)
		if herdrSeq.CompareAndSwap(last, next) {
			return next
		}
	}
}

// Annotate shows the run's state in herdr's sidebar. herdr has three display
// states, so done and failed are both shown as idle; the message tells them
// apart. A run that is gone is a clean no-op.
func (h *Herdr) Annotate(ctx context.Context, binding Binding, state DisplayState, message string) error {
	var herdrState string
	switch state {
	case DisplayWorking:
		herdrState = "working"
	case DisplayBlocked:
		herdrState = "blocked"
	case DisplayDone, DisplayFailed:
		herdrState = "idle"
	default:
		return fmt.Errorf("annotate herdr run: unknown display state %q (want working, blocked, done or failed)", state)
	}
	target, err := parseHerdrTarget(binding.Target)
	if err != nil {
		return err
	}
	pane, held, err := h.heldPane(ctx, target)
	if err != nil || !held {
		return err
	}
	if err := h.cliPaneReportAgent(ctx, pane.PaneID, herdrState, message, nextHerdrSeq()); err != nil && !herdrGone(err) {
		return fmt.Errorf("annotate herdr run %s: %w", target.Name, err)
	}
	return nil
}

// errHerdrNotOurPane means herdr holds a pane under the Binding's pane id but
// it is not the terminal the run was started in.
var errHerdrNotOurPane = errors.New("herdr pane is not the one this run was started in")

// heldPane fetches the run's pane. It reports false when the pane is gone
// (closed, or no server), and errHerdrNotOurPane when the pane id now names a
// different terminal. The pane's label plays no part: a person may rename it.
func (h *Herdr) heldPane(ctx context.Context, target herdrTarget) (herdrPane, bool, error) {
	pane, err := h.cliPaneGet(ctx, target.Pane)
	if err != nil {
		if herdrGone(err) {
			return herdrPane{}, false, nil
		}
		return herdrPane{}, false, err
	}
	if pane.TerminalID != target.Terminal {
		return herdrPane{}, false, fmt.Errorf("%w: pane %s has terminal %q, the run %s was started in %q",
			errHerdrNotOurPane, target.Pane, pane.TerminalID, target.Name, target.Terminal)
	}
	return pane, true, nil
}

// tagged lists every run herdr holds that this adapter tagged. No server is no
// runs, not an error.
func (h *Herdr) tagged(ctx context.Context) ([]herdrTarget, error) {
	panes, err := h.cliPaneList(ctx)
	if err != nil {
		if herdrGone(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list herdr panes: %w", err)
	}
	var out []herdrTarget
	for i := range panes {
		if t, ok := targetFromPane(&panes[i]); ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// closeTab closes one tab. Already closed is success.
func (h *Herdr) closeTab(ctx context.Context, tabID string) error {
	if err := h.cliTabClose(ctx, tabID); err != nil && !herdrGone(err) {
		return err
	}
	return nil
}

// shellQuote single-quotes s for the pane's interactive shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ---- herdr CLI surface ----------------------------------------------------

// herdr error codes the adapter gives meaning to.
const (
	herdrServerNotRunning  = "server_not_running"
	herdrPaneNotFound      = "pane_not_found"
	herdrTabNotFound       = "tab_not_found"
	herdrWorkspaceNotFound = "workspace_not_found"
)

// herdrError is an error herdr itself reported in its JSON envelope.
type herdrError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *herdrError) Error() string { return fmt.Sprintf("herdr: %s (%s)", e.Message, e.Code) }

// herdrGone reports whether err means the thing asked about is simply not
// there: the pane, tab or Space was closed, or no server is running (a stopped
// server holds nothing — the same rule as tmux's sessionAbsent).
func herdrGone(err error) bool {
	var herr *herdrError
	if !errors.As(err, &herr) {
		return false
	}
	switch herr.Code {
	case herdrPaneNotFound, herdrTabNotFound, herdrWorkspaceNotFound, herdrServerNotRunning:
		return true
	}
	return false
}

// herdrHint appends what to do about a failure Start cannot work around.
func herdrHint(err error) error {
	var herr *herdrError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("%w; install herdr >= %s on the daemon's PATH, or set the TaskDef's backend to tmux", err, HerdrMinVersion)
	case errors.As(err, &herr) && herr.Code == herdrServerNotRunning:
		return fmt.Errorf("%w; start herdr (run `herdr`) on this Host, or set the TaskDef's backend to tmux", err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w; herdr did not answer in time, check `herdr status`", err)
	}
	return fmt.Errorf("%w; check `herdr status` and that the Project opens in herdr", err)
}

// herdrPane is the part of herdr's pane record the adapter reads.
type herdrPane struct {
	PaneID      string `json:"pane_id"`
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	// TerminalID is herdr's id for the pane's terminal. It does not change
	// for the life of the pane and is not reused, unlike the pane id.
	TerminalID string `json:"terminal_id"`
	Label      string `json:"label"`
}

// herdrCreated is the ids of a freshly created Space or tab and its root pane.
type herdrCreated struct {
	WorkspaceID string
	TabID       string
	PaneID      string
	TerminalID  string
}

// herdrResult is the union of the result fields the adapter reads.
type herdrResult struct {
	Workspace struct {
		WorkspaceID string `json:"workspace_id"`
	} `json:"workspace"`
	Tab struct {
		TabID       string `json:"tab_id"`
		WorkspaceID string `json:"workspace_id"`
	} `json:"tab"`
	RootPane herdrPane   `json:"root_pane"`
	Pane     herdrPane   `json:"pane"`
	Panes    []herdrPane `json:"panes"`
	Source   struct {
		SourceWorkspaceID string `json:"source_workspace_id"`
	} `json:"source"`
}

func (r *herdrResult) created() herdrCreated {
	c := herdrCreated{WorkspaceID: r.Workspace.WorkspaceID, TabID: r.Tab.TabID, PaneID: r.RootPane.PaneID, TerminalID: r.RootPane.TerminalID}
	if c.WorkspaceID == "" {
		c.WorkspaceID = r.RootPane.WorkspaceID
	}
	if c.TabID == "" {
		c.TabID = r.RootPane.TabID
	}
	return c
}

// cliWorktreeOpen opens an existing git worktree as a Space under its Project.
func (h *Herdr) cliWorktreeOpen(ctx context.Context, projectPath, worktreePath, label string) (herdrCreated, error) {
	res, err := h.call(ctx, "worktree", "open", "--cwd", projectPath, "--path", worktreePath, "--label", label, "--no-focus")
	return res.created(), err
}

// cliWorktreeSource returns the id of the open Space for the checkout at
// path, or "" when herdr has none open.
func (h *Herdr) cliWorktreeSource(ctx context.Context, path string) (string, error) {
	res, err := h.call(ctx, "worktree", "list", "--cwd", path)
	return res.Source.SourceWorkspaceID, err
}

// cliTabCreate creates a tab in a Space.
func (h *Herdr) cliTabCreate(ctx context.Context, workspaceID, cwd, label string) (herdrCreated, error) {
	res, err := h.call(ctx, "tab", "create", "--workspace", workspaceID, "--cwd", cwd, "--label", label, "--no-focus")
	return res.created(), err
}

// cliWorkspaceCreate creates a Space.
func (h *Herdr) cliWorkspaceCreate(ctx context.Context, cwd, label string) (herdrCreated, error) {
	res, err := h.call(ctx, "workspace", "create", "--cwd", cwd, "--label", label, "--no-focus")
	return res.created(), err
}

// cliPaneRename sets a pane's label.
func (h *Herdr) cliPaneRename(ctx context.Context, paneID, label string) error {
	_, err := h.call(ctx, "pane", "rename", paneID, label)
	return err
}

// cliPaneRun types a command line and Enter into a pane. It prints nothing on
// success.
func (h *Herdr) cliPaneRun(ctx context.Context, paneID, command string) error {
	_, err := h.call(ctx, "pane", "run", paneID, command)
	return err
}

// cliPaneGet fetches one pane.
func (h *Herdr) cliPaneGet(ctx context.Context, paneID string) (herdrPane, error) {
	res, err := h.call(ctx, "pane", "get", paneID)
	if err == nil && res.Pane.PaneID == "" {
		err = errors.New("herdr pane get: no pane in the answer")
	}
	return res.Pane, err
}

// cliPaneList lists every pane in every Space.
func (h *Herdr) cliPaneList(ctx context.Context) ([]herdrPane, error) {
	res, err := h.call(ctx, "pane", "list")
	return res.Panes, err
}

// cliPaneReportAgent reports a display state for a pane.
func (h *Herdr) cliPaneReportAgent(ctx context.Context, paneID, state, message string, seq int64) error {
	args := []string{"pane", "report-agent", "--source", herdrAgent, "--agent", herdrAgent, "--state", state, "--seq", strconv.FormatInt(seq, 10)}
	if message != "" {
		args = append(args, "--message", message)
	}
	_, err := h.call(ctx, append(args, paneID)...)
	return err
}

// cliTabClose closes a tab. herdr closes the Space with its last tab, and
// leaves any git worktree in place.
func (h *Herdr) cliTabClose(ctx context.Context, tabID string) error {
	_, err := h.call(ctx, "tab", "close", tabID)
	return err
}

// call runs one herdr command under the per-call timeout and parses its JSON
// envelope: {"result":…} on stdout, or {"error":{"code":…}} — which herdr
// 0.9.0 prints on stderr with a non-zero exit. An error envelope on either
// stream is returned as a *herdrError.
func (h *Herdr) call(ctx context.Context, args ...string) (herdrResult, error) {
	cctx, cancel := context.WithTimeout(ctx, h.timeout())
	defer cancel()
	cmd := exec.CommandContext(cctx, "herdr", args...)
	// If herdr leaves a child holding the pipes, do not wait on it for ever.
	cmd.WaitDelay = time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()

	what := "herdr " + args[0] + " " + args[1]
	type envelope struct {
		Result *herdrResult `json:"result"`
		Error  *herdrError  `json:"error"`
	}
	var answer envelope
	out, errOut := strings.TrimSpace(string(stdout)), strings.TrimSpace(stderr.String())
	for _, stream := range []string{errOut, out} {
		var env envelope
		if stream != "" && json.Unmarshal([]byte(stream), &env) == nil {
			if env.Error != nil {
				return herdrResult{}, fmt.Errorf("%s: %w", what, env.Error)
			}
			answer = env
		}
	}
	if runErr != nil {
		if cctx.Err() != nil {
			return herdrResult{}, fmt.Errorf("%s: no answer within %s: %w", what, h.timeout(), cctx.Err())
		}
		return herdrResult{}, fmt.Errorf("%s: %w: %.300s", what, runErr, strings.TrimSpace(errOut+" "+out))
	}
	if answer.Result == nil {
		if out == "" {
			return herdrResult{}, nil
		}
		return herdrResult{}, fmt.Errorf("%s: unexpected output: %.200s", what, out)
	}
	return *answer.Result, nil
}
