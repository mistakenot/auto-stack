package daemon

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
)

// TickInterval is how often the running daemon ticks (Reap, Clean, Trigger
// evaluation). A condition the daemon repairs on its next tick can be seen for
// up to this long, so read-only checks give it this much slack.
const TickInterval = 60 * time.Second

// PendingStartTimeout is how long a run may stay pending before Reap's pending
// branch ends whatever its start left behind and fails it ("worker did not
// start"). `auto watch health` and `auto watch doctor --invariants` read the
// same value.
const PendingStartTimeout = 5 * time.Minute

// WorktreeTTL is how long after a run ends Clean keeps its worktree. A clean
// worktree of a run that ended longer ago than this is removed on the next
// tick; a dirty one is kept and logged as worktree_kept_dirty.
const WorktreeTTL = 24 * time.Hour

// LostGrace is how long a run with no recorded exit and no live session is
// given before Reap fails it as session_lost.
const LostGrace = lostGrace

// OrphanSession is a session this daemon instance started (it carries the
// instance's owner tag) that no active run row claims.
type OrphanSession struct {
	ProjectID string
	// Backend is the registered name of the Backend that listed it.
	Backend string
	Binding backend.Binding
}

// OrphanLookupFailure is a Backend call that failed while looking for orphan
// sessions. Op is "find" (an active run's session could not be looked up, so
// nothing can safely be called an orphan) or "list" (one Backend's sessions for
// one Project could not be listed).
type OrphanLookupFailure struct {
	Op        string
	ProjectID string
	Backend   string
	RunID     int64
	Err       error
}

// KnownProjects is every Project the daemon looks after for orphan purposes:
// the usable registered Projects plus every Project a stored run names, by id,
// with its path (the registry's, else the path the run recorded).
func KnownProjects(runs []model.RunRecord) map[string]string {
	projects := map[string]string{}
	if settingsPath, err := config.ProjectsPath(); err == nil {
		if settings, err := config.LoadGlobalConfig(settingsPath); err == nil {
			usable, _ := config.UsableGlobalConfig(settings)
			for _, project := range usable.Projects {
				projects[project.ID] = project.Path
			}
		}
	}
	for i := range runs {
		if _, ok := projects[runs[i].ProjectID]; !ok || projects[runs[i].ProjectID] == "" {
			projects[runs[i].ProjectID] = runs[i].ProjectPath
		}
	}
	return projects
}

// FindOrphanSessions lists, read-only, the sessions tagged with owner(project)
// on every registered Backend for every given Project that no active run
// claims. A running run claims its recorded Binding; every active run (pending
// or running) also claims the session Backend.Find returns for its run name, so
// a pending run's session, and a running run whose Target moved after Start,
// are never orphans. It never stops anything: ReconcileOrphans stops what it
// returns, and `auto watch doctor --invariants` reports it.
//
// When an active run's session cannot be looked up, it returns that single
// "find" failure and no orphans: any session might be that run's. A Backend
// that cannot be listed for a Project is a "list" failure; that Backend's
// remaining Projects are skipped and the other Backends still checked.
func FindOrphanSessions(ctx context.Context, backends *backend.Registry, defaultBackend string, runs []model.RunRecord, projectIDs []string, owner func(projectID string) string) ([]OrphanSession, []OrphanLookupFailure) {
	type claim struct{ manager, target string }
	claimed := map[claim]struct{}{}
	for i := range runs {
		run := &runs[i]
		if run.State != model.RunRunning && run.State != model.RunPending {
			continue
		}
		if run.State == model.RunRunning {
			claimed[claim{run.Backend, run.BackendTarget}] = struct{}{}
		}
		backendName := run.Backend
		if backendName == "" {
			backendName = defaultBackend
		}
		b, ok := backends.Get(backendName)
		if !ok {
			continue
		}
		binding, found, err := findOwnSession(ctx, b, runner.ScheduledRunName(run.ID, run.TaskID), owner(run.ProjectID))
		if err != nil {
			return nil, []OrphanLookupFailure{{Op: "find", ProjectID: run.ProjectID, Backend: b.Name(), RunID: run.ID, Err: err}}
		}
		if found {
			claimed[claim{binding.Manager, binding.Target}] = struct{}{}
		}
	}

	ids := slices.Clone(projectIDs)
	sort.Strings(ids)
	var orphans []OrphanSession
	var failures []OrphanLookupFailure
	for _, backendName := range backends.Names() {
		b, _ := backends.Get(backendName)
		for _, projectID := range ids {
			// Only sessions tagged with this instance are listed, so another
			// daemon's sessions for the same Project, and untagged ones from an
			// older build, are never seen here.
			held, err := b.List(ctx, owner(projectID))
			if err != nil {
				failures = append(failures, OrphanLookupFailure{Op: "list", ProjectID: projectID, Backend: backendName, Err: err})
				break
			}
			for _, binding := range held {
				if _, ok := claimed[claim{binding.Manager, binding.Target}]; ok {
					continue
				}
				orphans = append(orphans, OrphanSession{ProjectID: projectID, Backend: backendName, Binding: binding})
			}
		}
	}
	return orphans, failures
}
