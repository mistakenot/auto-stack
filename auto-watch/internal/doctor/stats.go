package doctor

import (
	"context"
	"os"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

// Stats is the ops block of `auto watch doctor`: numbers an operator reads
// before deciding anything is wrong. Stats never fail the command. A stat that
// could not be read is null and named in Unavailable with the reason.
type Stats struct {
	Backends    BackendStats      `json:"backends"`
	Store       StoreStats        `json:"store"`
	Disk        DiskStats         `json:"disk"`
	Runs        *RunStats         `json:"runs"`
	Failures24h *CountStats       `json:"failures_24h"`
	Backoff     BackoffStats      `json:"backoff"`
	Quarantined *QuarantineStats  `json:"quarantined"`
	OwedFires   *CountStats       `json:"owed_fires"`
	Projects    *ProjectStats     `json:"projects"`
	Unavailable map[string]string `json:"unavailable,omitempty"`
}

// BackendStats lists the registered Backends and the one a TaskDef with no
// backend field runs on. DefaultSource is "settings" (default_backend),
// "builtin", or "invalid" when the setting names an unregistered Backend (the
// watch_settings check then fails and Default is empty).
type BackendStats struct {
	Registered    []string `json:"registered"`
	Default       string   `json:"default"`
	DefaultSource string   `json:"default_source"`
}

// StoreStats describes the store file. SizeBytes includes the write-ahead log.
type StoreStats struct {
	Path          string `json:"path"`
	SchemaVersion *int   `json:"schema_version"`
	SizeBytes     *int64 `json:"size_bytes"`
}

// DiskStats is the free space on the filesystem holding the watch dir.
type DiskStats struct {
	Path      string `json:"path"`
	FreeBytes *int64 `json:"free_bytes"`
}

// RunStats counts the runs that are not yet terminal.
type RunStats struct {
	Active                  int    `json:"active"`
	Pending                 int    `json:"pending"`
	Running                 int    `json:"running"`
	OldestRunningAgeSeconds *int64 `json:"oldest_running_age_seconds"`
	PastDeadline            int    `json:"past_deadline"`
}

// CountStats is a total with its breakdown by reason.
type CountStats struct {
	Total    int            `json:"total"`
	ByReason map[string]int `json:"by_reason"`
}

// BackoffStats is the number of TaskDefs inside a failure-backoff window right
// now: a stored failure streak, not quarantined, whose window has not ended.
// Null when the store could not be read (or predates schema v5).
type BackoffStats struct {
	TaskDefs *int `json:"task_defs"`
}

// QuarantineStats lists the quarantined TaskDefs: no Trigger dispatches them
// until each is lifted.
type QuarantineStats struct {
	Total    int                  `json:"total"`
	TaskDefs []QuarantinedTaskDef `json:"task_defs"`
}

// QuarantinedTaskDef is one quarantined TaskDef with the command that lifts it.
type QuarantinedTaskDef struct {
	ProjectID     string `json:"project_id"`
	TaskID        string `json:"task_id"`
	TaskFailures  int    `json:"task_failures"`
	QuarantinedAt string `json:"quarantined_at"`
	Remediation   string `json:"remediation"`
}

// ProjectStats splits the registered Projects into the ones the daemon serves
// and the ones it skips (malformed id, missing path, duplicate).
type ProjectStats struct {
	Registered int `json:"registered"`
	Usable     int `json:"usable"`
	Skipped    int `json:"skipped"`
}

// collectStats gathers the ops stats. db is the read-only store, nil when
// there is none to read (storeReason says why).
func collectStats(ctx context.Context, o *Options, db *store.Store, storeReason string, now time.Time) Stats {
	stats := Stats{}
	unavailable := func(key, reason string) {
		if stats.Unavailable == nil {
			stats.Unavailable = map[string]string{}
		}
		stats.Unavailable[key] = reason
	}

	stats.Backends = BackendStats{Registered: append([]string{}, o.Backends...), Default: model.DefaultBackend, DefaultSource: "builtin"}
	if settings, err := config.ResolveSettings(o.Backends); err != nil {
		stats.Backends.Default, stats.Backends.DefaultSource = "", "invalid"
	} else if settings.DefaultBackend != "" {
		stats.Backends.Default, stats.Backends.DefaultSource = settings.DefaultBackend, "settings"
	}

	if path, err := config.DBPath(); err == nil {
		stats.Store.Path = path
		if info, statErr := os.Stat(path); statErr == nil {
			size := info.Size()
			if wal, walErr := os.Stat(path + "-wal"); walErr == nil {
				size += wal.Size()
			}
			stats.Store.SizeBytes = &size
		}
	}
	if dir, err := config.WatchDir(); err == nil {
		stats.Disk.Path = dir
		switch {
		case o.DiskFree == nil:
			unavailable("disk", "no free-space probe configured")
		default:
			if free, dfErr := o.DiskFree(dir); dfErr == nil {
				stats.Disk.FreeBytes = &free
			} else {
				unavailable("disk", dfErr.Error())
			}
		}
	}

	if projectsPath, err := config.ProjectsPath(); err != nil {
		unavailable("projects", err.Error())
	} else if cfg, loadErr := config.LoadGlobalConfig(projectsPath); loadErr != nil {
		unavailable("projects", loadErr.Error())
	} else {
		usable, skipped := config.UsableGlobalConfig(cfg)
		stats.Projects = &ProjectStats{Registered: len(cfg.Projects), Usable: len(usable.Projects), Skipped: len(skipped)}
	}

	if db == nil {
		unavailable("store", storeReason)
		return stats
	}
	if version, err := db.SchemaVersion(ctx); err == nil {
		stats.Store.SchemaVersion = &version
	}
	if active, err := db.ListRunsByStates(ctx, model.RunPending, model.RunRunning); err != nil {
		unavailable("runs", err.Error())
	} else {
		runs := &RunStats{Active: len(active)}
		var oldest time.Time
		for i := range active {
			run := &active[i]
			if run.State == model.RunPending {
				runs.Pending++
				continue
			}
			runs.Running++
			if oldest.IsZero() || run.StartedAt.Before(oldest) {
				oldest = run.StartedAt
			}
			if run.DeadlineAt != nil && run.DeadlineAt.Before(now) {
				runs.PastDeadline++
			}
		}
		if !oldest.IsZero() {
			age := int64(now.Sub(oldest).Seconds())
			runs.OldestRunningAgeSeconds = &age
		}
		stats.Runs = runs
	}
	if counts, err := db.FailureReasonCounts(ctx, now.Add(-24*time.Hour)); err != nil {
		unavailable("failures_24h", err.Error())
	} else {
		stats.Failures24h = newCountStats(counts)
	}
	if counts, err := db.OwedFireCounts(ctx); err != nil {
		unavailable("owed_fires", err.Error())
	} else {
		stats.OwedFires = newCountStats(counts)
	}
	// The store is opened read-only and never migrated here, so one from
	// before schema v5 has no streak table: both stats are then unavailable.
	if states, err := db.ListTaskFailureStates(ctx, ""); err != nil {
		unavailable("backoff", err.Error())
		unavailable("quarantined", err.Error())
	} else {
		backingOff := 0
		quarantined := &QuarantineStats{TaskDefs: []QuarantinedTaskDef{}}
		for i := range states {
			st := &states[i]
			switch {
			case st.Quarantined():
				quarantined.TaskDefs = append(quarantined.TaskDefs, QuarantinedTaskDef{
					ProjectID:     st.ProjectID,
					TaskID:        st.TaskID,
					TaskFailures:  st.TaskFailures,
					QuarantinedAt: st.QuarantinedAt.UTC().Format(time.RFC3339),
					Remediation:   daemon.UnquarantineCommand(st.ProjectID, st.TaskID),
				})
			case now.Before(daemon.NextEligible(st.ConsecutiveFailures, st.LastFailureAt)):
				backingOff++
			}
		}
		quarantined.Total = len(quarantined.TaskDefs)
		stats.Backoff.TaskDefs = &backingOff
		stats.Quarantined = quarantined
	}
	return stats
}

func newCountStats(byReason map[string]int) *CountStats {
	stats := &CountStats{ByReason: byReason}
	for _, count := range byReason {
		stats.Total += count
	}
	return stats
}
