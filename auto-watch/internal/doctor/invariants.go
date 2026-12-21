package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

// Invariant check statuses. unknown means the check could not be evaluated
// (a Backend call errored, the store is locked); it is reported but never a
// violation, so a flaky tmux or herdr call cannot fail the check.
const (
	InvariantOK       = "ok"
	InvariantViolated = "violated"
	InvariantUnknown  = "unknown"
)

// Invariant check names, in report order.
const (
	checkRunningLive     = "running_runs_live"
	checkPendingFresh    = "pending_runs_fresh"
	checkSingleActive    = "single_active_run"
	checkOrphanSessions  = "orphan_sessions"
	checkOrphanWorktrees = "orphan_worktrees"
	checkOrphanRunDirs   = "orphan_run_dirs"
	checkExpiredWorktree = "expired_worktrees"
)

// Violation codes.
const (
	CodeRunningSessionLost   = "running_run_session_lost"
	CodeRunningPastDeadline  = "running_run_past_deadline"
	CodePendingStale         = "pending_run_stale"
	CodeDuplicateActiveRun   = "duplicate_active_run"
	CodeOrphanSession        = "orphan_session"
	CodeOrphanWorktree       = "orphan_worktree"
	CodeOrphanRunDir         = "orphan_run_dir"
	CodeExpiredWorktreeLeft  = "expired_worktree"
	invariantBackendCallTime = 10 * time.Second
)

// Violation is one broken invariant: the shared validate() error shape (code,
// path, field, message, value) plus the run, Project and TaskDef it concerns
// and how to fix it.
type Violation struct {
	model.ValidationError
	RunID       *int64 `json:"run_id,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
	Remediation string `json:"remediation"`
}

// InvariantCheck is the outcome of one invariant: ok, violated (with the
// violations) or unknown (with the reasons it could not be evaluated). A check
// with both violations and unknowns is violated.
type InvariantCheck struct {
	Name       string      `json:"name"`
	Status     string      `json:"status"`
	Message    string      `json:"message"`
	Violations []Violation `json:"violations"`
	Unknown    []string    `json:"unknown,omitempty"`
}

// InvariantReport is what `auto watch doctor --invariants` prints. Status is
// violated when any check is, else unknown when any check is, else ok.
// Violations repeats every check's violations in one flat list.
type InvariantReport struct {
	Status     string           `json:"status"`
	CheckedAt  time.Time        `json:"checked_at"`
	Checks     []InvariantCheck `json:"checks"`
	Violations []Violation      `json:"violations"`
}

// InvariantOptions configures CheckInvariants.
type InvariantOptions struct {
	// Backends is the registry runs are checked against.
	Backends *backend.Registry
	// DefaultBackend resolves a run row with no backend; empty means the
	// registry default.
	DefaultBackend string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// HasViolations reports whether any check was violated.
func (r *InvariantReport) HasViolations() bool { return r.Status == InvariantViolated }

// CheckInvariants compares the watch store with the real world — live
// sessions on every registered Backend, worktrees under each known Project's
// watch worktrees dir, and run directories under the runs dir — and reports
// every invariant the daemon should hold. Its scope is what the daemon
// creates; Locks are not checked (interactive Workers hold them with no run
// row). It is read-only: the store is opened read-only and nothing is stopped,
// removed or fixed.
func CheckInvariants(ctx context.Context, opts *InvariantOptions) InvariantReport {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	report := InvariantReport{CheckedAt: now}

	dbPath, pathErr := config.DBPath()
	runsDir, runsErr := config.RunsDir()
	if err := errors.Join(pathErr, runsErr); err != nil {
		return finishReport(report, allUnknown("cannot resolve the watch paths: "+err.Error()))
	}

	// Disk is listed before the store is read: the daemon writes a row before
	// it creates the run dir or worktree it names, so anything on disk now
	// already has its row in the read that follows.
	runDirs, runDirsErr := listRunDirs(runsDir)

	db, storeCheck, reason := openStoreReadOnly(ctx)
	var runs []model.RunRecord
	if db != nil {
		defer func() { _ = db.Close() }()
		var err error
		runs, err = db.ListRunsFiltered(ctx, nil)
		if err != nil {
			return finishReport(report, allUnknown("cannot read runs from the store: "+err.Error()))
		}
	} else if storeCheck.Status != "ok" {
		return finishReport(report, allUnknown(reason))
	}
	// No store yet: nothing was created, so every check runs over no rows.

	projects := daemon.KnownProjects(runs)
	worktrees, worktreeErrs := listWorktrees(projects)
	// Rows written while the disk was listed (a run reserved meanwhile) are
	// picked up by a second read.
	if db != nil {
		if again, err := db.ListRunsFiltered(ctx, nil); err == nil {
			runs = again
		}
	}

	checks := []InvariantCheck{
		checkRunningRunsLive(ctx, opts, runs, now),
		checkPendingRunsFresh(runs, now),
		checkSingleActiveRun(runs),
		checkNoOrphanSessions(ctx, opts, db, dbPath, projects),
		checkNoOrphanWorktrees(runs, worktrees, worktreeErrs),
		checkNoOrphanRunDirs(runs, runsDir, runDirs, runDirsErr),
		checkExpiredWorktrees(ctx, db, runs, now),
	}
	return finishReport(report, checks)
}

func finishReport(report InvariantReport, checks []InvariantCheck) InvariantReport {
	report.Checks = checks
	report.Violations = []Violation{}
	report.Status = InvariantOK
	for i := range checks {
		report.Violations = append(report.Violations, checks[i].Violations...)
		switch checks[i].Status {
		case InvariantViolated:
			report.Status = InvariantViolated
		case InvariantUnknown:
			if report.Status == InvariantOK {
				report.Status = InvariantUnknown
			}
		}
	}
	return report
}

func allUnknown(reason string) []InvariantCheck {
	names := []string{checkRunningLive, checkPendingFresh, checkSingleActive, checkOrphanSessions, checkOrphanWorktrees, checkOrphanRunDirs, checkExpiredWorktree}
	checks := make([]InvariantCheck, 0, len(names))
	for _, name := range names {
		checks = append(checks, InvariantCheck{Name: name, Status: InvariantUnknown, Message: reason, Violations: []Violation{}, Unknown: []string{reason}})
	}
	return checks
}

// settle turns collected violations and unknowns into a check.
func settle(name, okMessage string, violations []Violation, unknown []string) InvariantCheck {
	check := InvariantCheck{Name: name, Violations: violations, Unknown: unknown}
	if check.Violations == nil {
		check.Violations = []Violation{}
	}
	switch {
	case len(violations) > 0:
		check.Status = InvariantViolated
		check.Message = fmt.Sprintf("%d violation(s)", len(violations))
	case len(unknown) > 0:
		check.Status = InvariantUnknown
		check.Message = fmt.Sprintf("could not be evaluated for %d object(s)", len(unknown))
	default:
		check.Status = InvariantOK
		check.Message = okMessage
	}
	return check
}

func runViolation(run *model.RunRecord, code, field, message, remediation string, value any) Violation {
	id := run.ID
	return Violation{
		ValidationError: model.ValidationError{
			Code: code, Path: fmt.Sprintf("runs/%d", run.ID), Field: field, Message: message, Value: value,
		},
		RunID: &id, ProjectID: run.ProjectID, TaskID: run.TaskID, Remediation: remediation,
	}
}

func runDeadline(run *model.RunRecord) time.Time {
	if run.DeadlineAt != nil {
		return *run.DeadlineAt
	}
	// Legacy rows with no deadline fall back to the daemon's 2h default.
	return run.StartedAt.Add(2 * time.Hour)
}

// checkRunningRunsLive: every running run has a live session in its Backend
// and is inside its deadline. A run past its deadline (plus one tick for Reap
// to act) is violated whatever its Backend says; under the deadline a Backend
// that reports the session lost after the lost grace is violated, and one that
// errors is unknown.
func checkRunningRunsLive(ctx context.Context, opts *InvariantOptions, runs []model.RunRecord, now time.Time) InvariantCheck {
	var violations []Violation
	var unknown []string
	count := 0
	for i := range runs {
		run := &runs[i]
		if run.State != model.RunRunning {
			continue
		}
		count++
		deadline := runDeadline(run)
		if now.After(deadline.Add(daemon.TickInterval)) {
			violations = append(violations, runViolation(run, CodeRunningPastDeadline, "deadline_at",
				fmt.Sprintf("run %d is still running %s after its deadline %s", run.ID, now.Sub(deadline).Round(time.Second), deadline.Format(time.RFC3339)),
				"check `auto watch health` for stop_unconfirmed or backend_unavailable on this run; is the daemon ticking (`auto watch doctor`)?",
				deadline.Format(time.RFC3339)))
			continue
		}
		backendName := run.Backend
		if backendName == "" {
			backendName = opts.DefaultBackend
		}
		b, ok := opts.Backends.Get(backendName)
		if !ok {
			unknown = append(unknown, fmt.Sprintf("run %d: backend %q is not registered in this build", run.ID, run.Backend))
			continue
		}
		if strings.TrimSpace(run.RuntimeDir) == "" || run.BackendTarget == "" {
			unknown = append(unknown, fmt.Sprintf("run %d: no runtime dir or backend target recorded", run.ID))
			continue
		}
		// Probe, never Status: tmux's Status removes a session it finds dead,
		// and this check must not change anything.
		prober, ok := b.(backend.Prober)
		if !ok {
			unknown = append(unknown, fmt.Sprintf("run %d: backend %q has no read-only status probe", run.ID, b.Name()))
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, invariantBackendCallTime)
		st, err := prober.Probe(callCtx, backend.Binding{Manager: run.Backend, Target: run.BackendTarget}, run.RuntimeDir)
		cancel()
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("run %d: %s status failed: %v", run.ID, b.Name(), err))
			continue
		}
		// Exited is not a violation: the run finished and the next Reap
		// records it. A daemon that never reaps shows on the heartbeat check.
		if st.State == backend.StatusLost && now.Sub(run.StartedAt) >= daemon.LostGrace+daemon.TickInterval {
			violations = append(violations, runViolation(run, CodeRunningSessionLost, "state",
				fmt.Sprintf("run %d is running in the store but its %s session %s is gone and no exit was recorded", run.ID, b.Name(), run.BackendTarget),
				"the running daemon fails it as session_lost on its next tick; if it stays, check the daemon is ticking (`auto watch doctor`)",
				run.BackendTarget))
		}
	}
	return settle(checkRunningLive, fmt.Sprintf("%d running run(s), each live and inside its deadline", count), violations, unknown)
}

// checkPendingRunsFresh: no run stays pending past the pending start timeout
// (daemon.PendingStartTimeout, the point at which Reap ends it), plus a tick.
func checkPendingRunsFresh(runs []model.RunRecord, now time.Time) InvariantCheck {
	var violations []Violation
	limit := daemon.PendingStartTimeout + daemon.TickInterval
	for i := range runs {
		run := &runs[i]
		if run.State != model.RunPending {
			continue
		}
		if age := now.Sub(run.StartedAt); age > limit {
			violations = append(violations, runViolation(run, CodePendingStale, "state",
				fmt.Sprintf("run %d has been pending for %s; the daemon ends a pending run after %s", run.ID, age.Round(time.Second), daemon.PendingStartTimeout),
				"look for a system_warning on this run in `auto watch logs` (its session could not be confirmed stopped), and check the daemon is ticking",
				run.StartedAt.Format(time.RFC3339)))
		}
	}
	return settle(checkPendingFresh, fmt.Sprintf("no run pending longer than %s", daemon.PendingStartTimeout), violations, nil)
}

// checkSingleActiveRun: at most one active run per (Project, TaskDef,
// resource key).
func checkSingleActiveRun(runs []model.RunRecord) InvariantCheck {
	type key struct{ project, task, resource string }
	groups := map[key][]*model.RunRecord{}
	var order []key
	for i := range runs {
		run := &runs[i]
		if run.State != model.RunPending && run.State != model.RunRunning {
			continue
		}
		k := key{run.ProjectID, run.TaskID, run.ResourceKey}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], run)
	}
	var violations []Violation
	for _, k := range order {
		group := groups[k]
		if len(group) < 2 {
			continue
		}
		ids := make([]int64, 0, len(group))
		for _, run := range group {
			ids = append(ids, run.ID)
		}
		for _, run := range group[1:] {
			violations = append(violations, runViolation(run, CodeDuplicateActiveRun, "resource_key",
				fmt.Sprintf("runs %v are all active for Project %s, TaskDef %s, resource key %q", ids, k.project, k.task, k.resource),
				"the store should forbid this (uniq_runs_active); end the active runs with `auto watch clean --force` and report the bug",
				ids))
		}
	}
	return settle(checkSingleActive, "at most one active run per (Project, TaskDef, resource key)", violations, nil)
}

// checkNoOrphanSessions: no session this store's daemon started (tagged with
// its instance id) is held by a Backend with no active run claiming it. It
// uses the startup reconcile's own lookup, read-only, twice: a session counts
// only if both passes call it an orphan, so a run started between the store
// read and the Backend listing is not reported.
func checkNoOrphanSessions(ctx context.Context, opts *InvariantOptions, db *store.Store, dbPath string, projects map[string]string) InvariantCheck {
	instance, ok, err := store.ReadInstanceID(dbPath)
	if err != nil {
		return settle(checkOrphanSessions, "", nil, []string{err.Error()})
	}
	if !ok || db == nil {
		return settle(checkOrphanSessions, "no instance id yet: this store's daemon has started no session", nil, nil)
	}
	owner := func(projectID string) string { return projectID + "@" + instance }
	pass := func() (map[backend.Binding]daemon.OrphanSession, []string, error) {
		runs, err := db.ListRunsFiltered(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
		ids := make([]string, 0, len(projects))
		for id := range projects {
			ids = append(ids, id)
		}
		for i := range runs {
			if _, known := projects[runs[i].ProjectID]; !known {
				ids = append(ids, runs[i].ProjectID)
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, invariantBackendCallTime)
		defer cancel()
		orphans, failures := daemon.FindOrphanSessions(callCtx, opts.Backends, opts.DefaultBackend, runs, ids, owner)
		var unknown []string
		for _, f := range failures {
			if f.Op == "find" {
				unknown = append(unknown, fmt.Sprintf("%s: could not look up run %d's session: %v", f.Backend, f.RunID, f.Err))
			} else {
				unknown = append(unknown, fmt.Sprintf("%s: could not list sessions for Project %s: %v", f.Backend, f.ProjectID, f.Err))
			}
		}
		found := map[backend.Binding]daemon.OrphanSession{}
		for _, o := range orphans {
			found[o.Binding] = o
		}
		return found, unknown, nil
	}
	first, unknown, err := pass()
	if err != nil {
		return settle(checkOrphanSessions, "", nil, []string{"cannot read runs from the store: " + err.Error()})
	}
	if len(first) > 0 {
		second, again, err := pass()
		if err != nil {
			return settle(checkOrphanSessions, "", nil, []string{"cannot read runs from the store: " + err.Error()})
		}
		unknown = append(unknown, again...)
		for binding := range first {
			if _, still := second[binding]; !still {
				delete(first, binding)
			}
		}
	}
	bindings := make([]backend.Binding, 0, len(first))
	for binding := range first {
		bindings = append(bindings, binding)
	}
	sort.Slice(bindings, func(i, j int) bool {
		if bindings[i].Manager != bindings[j].Manager {
			return bindings[i].Manager < bindings[j].Manager
		}
		return bindings[i].Target < bindings[j].Target
	})
	var violations []Violation
	for _, binding := range bindings {
		o := first[binding]
		violations = append(violations, Violation{
			ValidationError: model.ValidationError{
				Code: CodeOrphanSession, Path: binding.Manager + ":" + binding.Target, Field: "binding",
				Message: fmt.Sprintf("%s session %s carries this daemon's owner tag but no active run points at it", binding.Manager, binding.Target),
				Value:   map[string]string{"manager": binding.Manager, "target": binding.Target},
			},
			ProjectID:   o.ProjectID,
			Remediation: "restart the daemon (`auto watch start`): its startup reconcile stops orphan sessions",
		})
	}
	return settle(checkOrphanSessions, "every session this daemon started has an active run", violations, dedupe(unknown))
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

type worktreeEntry struct {
	projectID string
	path      string
}

// listWorktrees lists the directories under each known Project's watch
// worktrees dir.
func listWorktrees(projects map[string]string) ([]worktreeEntry, []string) {
	ids := make([]string, 0, len(projects))
	for id := range projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []worktreeEntry
	var errs []string
	for _, id := range ids {
		if strings.TrimSpace(projects[id]) == "" {
			continue
		}
		dir := config.WorktreesDir(projects[id])
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("cannot read %s: %v", dir, err))
			}
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				out = append(out, worktreeEntry{projectID: id, path: filepath.Join(dir, entry.Name())})
			}
		}
	}
	return out, errs
}

// checkNoOrphanWorktrees: every directory under a Project's watch worktrees
// dir is the worktree_path of some run row.
func checkNoOrphanWorktrees(runs []model.RunRecord, worktrees []worktreeEntry, listErrs []string) InvariantCheck {
	claimed := map[string]bool{}
	for i := range runs {
		if wt := strings.TrimSpace(runs[i].WorktreePath); wt != "" {
			claimed[filepath.Clean(wt)] = true
		}
	}
	var violations []Violation
	for _, wt := range worktrees {
		if claimed[filepath.Clean(wt.path)] {
			continue
		}
		if _, err := os.Stat(wt.path); err != nil {
			continue // removed since it was listed
		}
		violations = append(violations, Violation{
			ValidationError: model.ValidationError{
				Code: CodeOrphanWorktree, Path: wt.path, Field: "worktree_path",
				Message: fmt.Sprintf("worktree %s is under the watch worktrees dir but no run row names it", wt.path),
				Value:   wt.path,
			},
			ProjectID:   wt.projectID,
			Remediation: fmt.Sprintf("inspect it for work worth keeping, then `git worktree remove %s` from the Project", wt.path),
		})
	}
	return settle(checkOrphanWorktrees, fmt.Sprintf("%d worktree(s), each named by a run row", len(worktrees)), violations, listErrs)
}

// listRunDirs lists the numeric run directories under the runs dir.
func listRunDirs(runsDir string) (map[int64]string, error) {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[int64]string{}, nil
		}
		return nil, err
	}
	dirs := map[int64]string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil {
			continue // not a run dir
		}
		dirs[id] = filepath.Join(runsDir, entry.Name())
	}
	return dirs, nil
}

// checkNoOrphanRunDirs: every numeric directory under the runs dir has a run
// row with that id.
func checkNoOrphanRunDirs(runs []model.RunRecord, runsDir string, dirs map[int64]string, listErr error) InvariantCheck {
	if listErr != nil {
		return settle(checkOrphanRunDirs, "", nil, []string{fmt.Sprintf("cannot read %s: %v", runsDir, listErr)})
	}
	rows := map[int64]bool{}
	for i := range runs {
		rows[runs[i].ID] = true
	}
	ids := make([]int64, 0, len(dirs))
	for id := range dirs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var violations []Violation
	for _, id := range ids {
		if rows[id] {
			continue
		}
		dir := dirs[id]
		if _, err := os.Stat(dir); err != nil {
			continue // removed since it was listed (retention removes the dir, then the row)
		}
		runID := id
		violations = append(violations, Violation{
			ValidationError: model.ValidationError{
				Code: CodeOrphanRunDir, Path: dir, Field: "runtime_dir",
				Message: fmt.Sprintf("run dir %s has no run row with id %d", dir, id),
				Value:   dir,
			},
			RunID:       &runID,
			Remediation: "the daemon removes an orphan run dir once it is 24h old; to remove it now, `rm -r " + dir + "`",
		})
	}
	return settle(checkOrphanRunDirs, fmt.Sprintf("%d run dir(s), each with a run row", len(dirs)), violations, nil)
}

// checkExpiredWorktrees: a run that ended longer ago than the worktree TTL
// (plus a tick for Clean to act) has no worktree left, unless the daemon kept
// it on purpose because it had uncommitted work (a worktree_kept_dirty Event,
// or, when retention has pruned that Event, a dirty `git status`).
func checkExpiredWorktrees(ctx context.Context, db *store.Store, runs []model.RunRecord, now time.Time) InvariantCheck {
	var violations []Violation
	var unknown []string
	kept := 0
	cutoff := now.Add(-(daemon.WorktreeTTL + daemon.TickInterval))
	for i := range runs {
		run := &runs[i]
		if run.State != model.RunCompleted && run.State != model.RunFailed {
			continue
		}
		wt := strings.TrimSpace(run.WorktreePath)
		if wt == "" || run.CompletedAt.IsZero() || !run.CompletedAt.Before(cutoff) {
			continue
		}
		if _, err := os.Stat(wt); err != nil {
			continue // the path is stale, but no worktree is left
		}
		if db != nil {
			seen, err := db.CountRunEventsByType(ctx, run.ID, "worktree_kept_dirty")
			if err != nil {
				unknown = append(unknown, fmt.Sprintf("run %d: cannot read its events: %v", run.ID, err))
				continue
			}
			if seen > 0 {
				kept++
				continue
			}
		}
		// No keep Event is not proof: event retention can prune it before the
		// next tick logs it again. Ask git the question the daemon asks; a
		// worktree git cannot read is kept by the daemon too, so it is unknown.
		gitCtx, cancel := context.WithTimeout(ctx, invariantBackendCallTime)
		dirty, err := gitx.IsDirty(gitCtx, wt)
		cancel()
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("run %d: cannot tell whether worktree %s has uncommitted work: %v", run.ID, wt, err))
			continue
		}
		if dirty {
			kept++
			continue
		}
		violations = append(violations, runViolation(run, CodeExpiredWorktreeLeft, "worktree_path",
			fmt.Sprintf("run %d ended %s ago but its worktree %s is still on disk", run.ID, now.Sub(run.CompletedAt).Round(time.Minute), wt),
			"check `auto watch logs` for a worktree removal system_warning on this run; the daemon retries every tick",
			wt))
	}
	msg := fmt.Sprintf("no worktree left past the %s TTL", daemon.WorktreeTTL)
	if kept > 0 {
		msg += fmt.Sprintf(" (%d kept on purpose with uncommitted work)", kept)
	}
	return settle(checkExpiredWorktree, msg, violations, unknown)
}
