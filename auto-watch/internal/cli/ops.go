package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/bus"
	sharedconfig "github.com/mistakenot/auto-shared/config"
	"github.com/mistakenot/auto-shared/transport"
	"github.com/mistakenot/auto-shared/version"
	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/doctor"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/rpcmethods"
	"github.com/mistakenot/auto-watch/internal/rpcserver"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/mistakenot/auto-watch/internal/timeparse"
	"github.com/spf13/cobra"
)

func newStartCmd(application *app.App) *cobra.Command {
	var once bool
	var rpcAddr string
	var readyFile string
	var hookAddr string
	var ctlEvents bool
	var retentionDays int
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Run the daemon in this terminal",
		Long: `Run the daemon in this terminal until you stop it. For normal use install it as
a service with "auto watch daemon install". Only one daemon can run per user.

It checks every registered project once a minute, and reads each project.json
again every time. It reads ~/.auto/watch/settings.json only at start, so restart
it after changing that file. An invalid settings.json stops the start; an
invalid project.json is a warning.

It prints each event as it happens. "auto watch logs" shows them later.`,
		Example: `  auto watch start
  auto watch start --retention-days 30`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := config.EnsureGlobalDirs(); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			lockPath, err := config.LockPath()
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			lock, err := daemon.AcquireLock(lockPath)
			if err != nil {
				if errors.Is(err, daemon.ErrDaemonAlreadyRunning) {
					return &ExitError{Code: 1, Err: errors.New("autowatch daemon is already running; inspect auto watch status or stop the existing daemon")}
				}
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = lock.Release() }()

			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()

			// Host-level watch settings: the default Backend and the quarantine
			// threshold. Unlike a bad TaskDef, which the tick skips per entry, a
			// bad default would misroute every TaskDef with no backend field, so
			// it is a usage error that stops the start. They are resolved before
			// the preflight so the start prints this one message rather than the
			// doctor's watch_settings check as well.
			watchSettings, err := config.ResolveSettings(application.Backends.Names())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defaultBackend := watchSettings.DefaultBackend

			// Startup preflight: the store is already open (openStore above), so
			// the only remaining fatal checks are the settings dir and host
			// config. Everything else (tmux, claude, git, an invalid Project
			// config) is printed as a warning and does NOT stop the daemon — the
			// tick validates each TaskDef per entry and skips the bad ones. This is
			// what keeps a missing tmux or one bad Project from crash-looping the
			// daemon under Restart=always.
			checks, fatalFailed := doctor.Preflight(cmd.Context(), application.CWD, application.Backends.Names())
			for i := range checks {
				if checks[i].Status == "ok" {
					continue
				}
				writeDoctorCheck(cmd.ErrOrStderr(), &checks[i])
			}
			if fatalFailed {
				return &ExitError{Code: 1, Err: errors.New("fatal preflight check failed; cannot start daemon")}
			}

			// The store's instance id scopes every session this daemon starts,
			// lists and stops. A file that cannot be read, is malformed or cannot
			// be created stops the start here (doctor reports the same condition
			// as instance_id): running on with a fresh id would disown sessions
			// already running, and running with none would start no run at all.
			if _, err := db.InstanceID(); err != nil {
				return &ExitError{Code: 1, Err: err}
			}

			hub := bus.NewHub()
			service := daemon.New(db, application.Backends, cmd.OutOrStdout(), application.Now, hub)
			service.SetRetentionDays(retentionDays)
			if err := service.SetDefaultBackend(defaultBackend); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			service.SetQuarantineAfter(watchSettings.QuarantineAfterFailures)
			service.SetGitTimeout(watchSettings.GitTimeoutDuration())
			if once {
				if err := writePIDMetadata(); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				// A once-tick records the heartbeat like every loop tick, so
				// `auto watch health` does not report stale_heartbeat after it.
				tickErr := service.Tick(cmd.Context())
				if hbWriter := newHeartbeatWriter(cmd.ErrOrStderr()); hbWriter != nil {
					if hbErr := hbWriter.Record(nowUTC(application.Now), tickErr); hbErr != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "autowatch heartbeat write failed: %v\n", hbErr)
					}
				}
				if tickErr != nil {
					return &ExitError{Code: 1, Err: tickErr}
				}
				service.WaitWorkers()
				time.Sleep(250 * time.Millisecond)
				if err := service.Reap(cmd.Context()); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}

			// Compute default RPC address if not provided.
			if rpcAddr == "" {
				watchDir, wdErr := config.WatchDir()
				if wdErr != nil {
					return &ExitError{Code: 1, Err: wdErr}
				}
				rpcAddr = "unix://" + filepath.Join(watchDir, "rpc.sock")
			}

			// Build the RPC handlers (hub created above so the daemon service
			// can emit watch.task.* lifecycle events).
			startedAt := time.Now()
			hostID := sharedconfig.HostIDQuietly()
			// Serve only the usable subset (valid id, existing path, no
			// duplicates) so derivation and RPC ignore stale/malformed entries
			// rather than the daemon refusing to run for the good projects.
			regProvider := func() sharedconfig.ProjectsConfig {
				p, _ := sharedconfig.ProjectsConfigPath()
				cfg, err := sharedconfig.LoadProjects(p)
				if err != nil {
					return sharedconfig.ProjectsConfig{Projects: []sharedconfig.ProjectRef{}}
				}
				usable, _ := cfg.Usable()
				return usable
			}
			handlers := rpcmethods.New(service, hostID, version.Version, startedAt, hub, ctlEvents, regProvider)

			// Bind both listeners before entering the run loop (fail fast).
			rpcLn, lnErr := transport.Listen(rpcAddr)
			if lnErr != nil {
				return &ExitError{Code: 1, Err: fmt.Errorf("bind RPC listener on %s: %w; stop what is using it, or pass another address with --rpc-addr", rpcAddr, lnErr)}
			}
			defer func() { _ = rpcLn.Close() }()

			hookLn, hlErr := net.Listen("tcp", hookAddr)
			if hlErr != nil {
				return &ExitError{Code: 1, Err: fmt.Errorf("bind hook listener on %s: %w; stop what is using it, or pass another address with --hook-addr", hookAddr, hlErr)}
			}
			defer func() { _ = hookLn.Close() }()

			// Emit ctl.health if control-plane events are enabled.
			if ctlEvents {
				ev, evErr := bus.NewEvent(bus.TypeCtlHealth, "auto/watch/daemon", nil)
				if evErr == nil {
					hub.Broadcast(ev)
				}
			}

			// Write ready-file with resolved listener addresses.
			if readyFile != "" {
				readyData := map[string]string{
					"addr":     rpcLn.Addr().String(),
					"hookAddr": hookLn.Addr().String(),
				}
				readyJSON, rjErr := json.Marshal(readyData)
				if rjErr != nil {
					return &ExitError{Code: 1, Err: rjErr}
				}
				readyJSON = append(readyJSON, '\n')
				if wfErr := os.WriteFile(readyFile, readyJSON, 0o644); wfErr != nil {
					return &ExitError{Code: 1, Err: wfErr}
				}
			}

			// Persist PID metadata with resolved listener addresses.
			if err := writePIDMetadataWithAddrs(rpcLn.Addr().String(), hookLn.Addr().String()); err != nil {
				return &ExitError{Code: 1, Err: err}
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			errCh := make(chan error, 3)

			// Heartbeat writer: every tick (initial and loop) records liveness so
			// `auto watch health` can report a stale daemon. A write failure is
			// logged, never fatal.
			hbWriter := newHeartbeatWriter(cmd.ErrOrStderr())

			// Run initial tick, then every loop tick, through the crash-safe
			// wrapper: a tick error (even a store failure) is logged to stderr and
			// recorded in the heartbeat's last_error, and the loop CONTINUES, so a
			// transient fault never exits the process into a Restart=always crash
			// loop. Only openStore/Migrate (above) and listener binding are fatal.
			runTick(ctx, service, hbWriter, cmd.ErrOrStderr(), application.Now)

			// RPC server goroutine.
			rpcSrv := rpcserver.New(rpcLn, handlers, hub, ctlEvents)
			go func() { errCh <- rpcSrv.Serve(ctx) }()

			// HTTP hook-ingest server goroutine.
			hookSrv := &http.Server{
				Handler:           rpcserver.HookIngest(hub, hostID, regProvider, ctlEvents),
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				sErr := hookSrv.Serve(hookLn)
				if sErr == http.ErrServerClosed {
					errCh <- nil
				} else {
					errCh <- sErr
				}
			}()

			// Tick loop.
			ticker := time.NewTicker(daemon.TickInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = hookSrv.Shutdown(shutdownCtx)
					cancel()
					return nil
				case lErr := <-errCh:
					if lErr != nil {
						shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						_ = hookSrv.Shutdown(shutdownCtx)
						cancel()
						return &ExitError{Code: 1, Err: lErr}
					}
				case <-ticker.C:
					runTick(ctx, service, hbWriter, cmd.ErrOrStderr(), application.Now)
				}
			}
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "run one check then exit")
	_ = cmd.Flags().MarkHidden("once")
	cmd.Flags().StringVar(&rpcAddr, "rpc-addr", "", "address for other auto tools to connect to: unix:///path or tcp://host:port (default unix://~/.auto/watch/rpc.sock)")
	cmd.Flags().StringVar(&readyFile, "ready-file", "", "write the addresses in use to this `file`, as JSON (addr, hookAddr), once it accepts connections")
	cmd.Flags().StringVar(&hookAddr, "hook-addr", doctor.DefaultHookAddr, "host:port that receives events from agent hooks")
	cmd.Flags().BoolVar(&ctlEvents, "ctl-events", false, "also send connected tools the daemon's own ctl.* events")
	cmd.Flags().IntVar(&retentionDays, "retention-days", daemon.DefaultRetentionDays, "delete finished runs, their files and events after this many days")
	return cmd
}

func newDoctorCmd(application *app.App) *cobra.Command {
	var jsonOutput bool
	var hookAddr string
	var rpcAddr string
	var invariants bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that auto watch is set up properly",
		Long: `Check that auto watch is set up properly: tmux, claude and git, the settings,
this repo's project.json, everything that would stop the daemon from starting,
and whether it is running. Read-only and quick. Each check is ok, warn, fail or
unknown, with what to do about it. Exits 1 when any check is fail. The stats at
the end never fail the command.

Run it in the repo after you edit .auto/watch/project.json by hand: the
project_config check lists every invalid field at once. The watch_settings check
does the same for ~/.auto/watch/settings.json.

Which command to use: status says whether the daemon is on, health whether
anything is failing, doctor whether it is set up properly.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if invariants {
				return runInvariants(cmd, application)
			}
			report := doctor.Diagnose(cmd.Context(), &doctor.Options{
				CWD:      application.CWD,
				Backends: application.Backends.Names(),
				Now:      application.Now,
				Runner:   application.Runner,
				HookAddr: hookAddr,
				RPCAddr:  rpcAddr,
				DiskFree: diskFreeBytes,
			})
			if jsonOutput {
				if err := textout.WriteJSON(cmd.OutOrStdout(), report); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			} else {
				for i := range report.Checks {
					writeDoctorCheck(cmd.OutOrStdout(), &report.Checks[i])
				}
				writeDoctorStats(cmd.OutOrStdout(), &report.Stats)
			}
			if doctor.HasFailures(report.Checks) {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	cmd.Flags().StringVar(&hookAddr, "hook-addr", "", "--hook-addr the daemon is started with (default: the installed service's, else "+doctor.DefaultHookAddr+")")
	cmd.Flags().StringVar(&rpcAddr, "rpc-addr", "", "--rpc-addr the daemon is started with (default: the installed service's, else the socket in ~/.auto/watch)")
	cmd.Flags().BoolVar(&invariants, "invariants", false, "instead of the quick checks, compare the recorded runs with the sessions, worktrees and run folders that exist; always JSON, exits 1 on any mismatch")
	cmd.MarkFlagsMutuallyExclusive("invariants", "hook-addr")
	cmd.MarkFlagsMutuallyExclusive("invariants", "rpc-addr")
	return cmd
}

// runInvariants runs `auto watch doctor --invariants`: a read-only comparison
// of the store with the real world. It always prints JSON (the report is
// evidence an agent attaches) and exits 1 when any invariant is violated; a
// check that could not be evaluated is unknown and does not fail the command.
func runInvariants(cmd *cobra.Command, application *app.App) error {
	defaultBackend := ""
	if settings, err := config.ResolveSettings(application.Backends.Names()); err == nil {
		defaultBackend = settings.DefaultBackend
	}
	report := doctor.CheckInvariants(cmd.Context(), &doctor.InvariantOptions{
		Backends:       application.Backends,
		DefaultBackend: defaultBackend,
		Now:            application.Now,
	})
	if err := textout.WriteJSON(cmd.OutOrStdout(), report); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	if report.HasViolations() {
		fmt.Fprintf(cmd.ErrOrStderr(), "%d invariant violation(s); each carries its remediation\n", len(report.Violations))
		return &ExitError{Code: 1}
	}
	return nil
}

// writeDoctorCheck prints one check as text: its status line, then, indented,
// every error or detail behind it and the remediation.
func writeDoctorCheck(w io.Writer, check *model.DoctorCheck) {
	indent := func(text string) string { return strings.ReplaceAll(text, "\n", "\n    ") }
	fmt.Fprintf(w, "%s: %s - %s\n", check.Name, check.Status, check.Message)
	for i := range check.Errors {
		fmt.Fprintf(w, "  error: %s\n", indent(textout.FormatValidationErrors(check.Errors[i:i+1])))
	}
	if check.Details != "" {
		fmt.Fprintf(w, "  details: %s\n", indent(check.Details))
	}
	if check.Remediation != "" {
		fmt.Fprintf(w, "  remediation: %s\n", check.Remediation)
	}
}

// writeDoctorStats prints the doctor's ops stats as a short text block. A stat
// that could not be read prints as "unknown" with the reason at the end.
func writeDoctorStats(w io.Writer, stats *doctor.Stats) {
	num := func(value *int64) string {
		if value == nil {
			return "unknown"
		}
		return strconv.FormatInt(*value, 10)
	}
	byReason := func(counts *doctor.CountStats) string {
		if counts == nil {
			return "unknown"
		}
		reasons := make([]string, 0, len(counts.ByReason))
		for reason := range counts.ByReason {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		parts := make([]string, 0, len(reasons))
		for _, reason := range reasons {
			parts = append(parts, fmt.Sprintf("%s=%d", reason, counts.ByReason[reason]))
		}
		if len(parts) == 0 {
			return strconv.Itoa(counts.Total)
		}
		return fmt.Sprintf("%d (%s)", counts.Total, strings.Join(parts, " "))
	}

	fmt.Fprintln(w, "stats:")
	defaultBackend := stats.Backends.Default
	if stats.Backends.DefaultSource == "invalid" {
		defaultBackend = "invalid"
	}
	fmt.Fprintf(w, "  backends: %s (default: %s, from %s)\n", strings.Join(stats.Backends.Registered, ", "), defaultBackend, stats.Backends.DefaultSource)
	schema := "unknown"
	if stats.Store.SchemaVersion != nil {
		schema = fmt.Sprintf("v%d", *stats.Store.SchemaVersion)
	}
	fmt.Fprintf(w, "  store: schema %s, %s bytes\n", schema, num(stats.Store.SizeBytes))
	fmt.Fprintf(w, "  disk free: %s bytes on %s\n", num(stats.Disk.FreeBytes), stats.Disk.Path)
	if runs := stats.Runs; runs != nil {
		oldest := "none"
		if runs.OldestRunningAgeSeconds != nil {
			oldest = (time.Duration(*runs.OldestRunningAgeSeconds) * time.Second).String()
		}
		fmt.Fprintf(w, "  runs: active=%d (pending=%d running=%d), oldest running: %s, past deadline: %d\n",
			runs.Active, runs.Pending, runs.Running, oldest, runs.PastDeadline)
	} else {
		fmt.Fprintln(w, "  runs: unknown")
	}
	fmt.Fprintf(w, "  failures 24h: %s\n", byReason(stats.Failures24h))
	backoff := "unknown"
	if stats.Backoff.TaskDefs != nil {
		backoff = strconv.Itoa(*stats.Backoff.TaskDefs)
	}
	fmt.Fprintf(w, "  TaskDefs in backoff: %s\n", backoff)
	if quarantined := stats.Quarantined; quarantined != nil {
		fmt.Fprintf(w, "  TaskDefs quarantined: %d\n", quarantined.Total)
		for i := range quarantined.TaskDefs {
			q := &quarantined.TaskDefs[i]
			fmt.Fprintf(w, "    %s/%s since %s; lift with: %s\n", q.ProjectID, q.TaskID, q.QuarantinedAt, q.Remediation)
		}
	} else {
		fmt.Fprintln(w, "  TaskDefs quarantined: unknown")
	}
	fmt.Fprintf(w, "  owed fires: %s\n", byReason(stats.OwedFires))
	if projects := stats.Projects; projects != nil {
		fmt.Fprintf(w, "  projects: %d registered, %d usable, %d skipped\n", projects.Registered, projects.Usable, projects.Skipped)
	} else {
		fmt.Fprintln(w, "  projects: unknown")
	}
	keys := make([]string, 0, len(stats.Unavailable))
	for key := range stats.Unavailable {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(w, "  unavailable %s: %s\n", key, stats.Unavailable[key])
	}
}

// eventLevels is every level a Watch Event is logged at.
var eventLevels = []string{"info", "warn", "error"}

func newLogsCmd(application *app.App) *cobra.Command {
	var limit int
	var projectID string
	var taskID string
	var level string
	var since string
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show what the daemon decided and did",
		Long: `Show what the daemon decided and did: runs started and finished, fires skipped
and why, invalid config, warnings. Newest first, across all projects. Filters
combine. For what a run printed, use "auto watch run get".

Events that explain a missing run: task_skipped_dedup (the last one was still
going), task_backoff (waiting after a failure), task_quarantined, config_warning
(invalid task or project), trigger_invalid. A cron that is not due, or whose
branch has not changed, logs nothing.`,
		Example: `  auto watch logs --since 1h
  auto watch logs --project my-project --task triage-prs --level error`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()
			level = config.NormalizeID(level)
			if level != "" && !slices.Contains(eventLevels, level) {
				return &ExitError{Code: 1, Err: fmt.Errorf("invalid --level %q; valid values: %s", level, strings.Join(eventLevels, ", "))}
			}
			var sinceTime *time.Time
			if since != "" {
				parsed, err := timeparse.ParseSince(nowUTC(application.Now), since)
				if err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				sinceTime = &parsed
			}
			events, err := db.ListEvents(cmd.Context(), &store.EventFilter{
				Limit:     limit,
				ProjectID: config.NormalizeID(projectID),
				TaskID:    config.NormalizeID(taskID),
				Level:     level,
				Since:     sinceTime,
			})
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if jsonOutput {
				if err := textout.WriteJSON(cmd.OutOrStdout(), map[string]any{"events": events}); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}
			for i := range events {
				fmt.Fprintln(cmd.OutOrStdout(), textout.FormatEventLine(&events[i]))
			}
			return nil
		},
	}
	cmd.Flags().IntVarP(&limit, "n", "n", 50, "most events to show")
	cmd.Flags().StringVar(&projectID, "project", "", "only events of this project id (default: all projects)")
	cmd.Flags().StringVar(&taskID, "task", "", "only events of this task id")
	cmd.Flags().StringVar(&level, "level", "", "only events at exactly this level: "+strings.Join(eventLevels, ", "))
	cmd.Flags().StringVar(&since, "since", "", "only events since then: "+timeparse.Formats)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	return cmd
}

func newStatusCmd(application *app.App) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether the daemon is running and what it serves",
		Long: `Show whether the daemon is running, the registered projects with their trigger
counts, how many runs there were in the last 24 hours by state, and how many
health issues there are.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			settingsPath, err := config.ProjectsPath()
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			settings, err := config.LoadGlobalConfig(settingsPath)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if errs := config.ValidateGlobalConfig(settings); len(errs) > 0 {
				return &ExitError{Code: 1, Err: fmt.Errorf("the project registry %s is invalid; edit it to fix:\n%s", settingsPath, textout.FormatValidationErrors(errs))}
			}
			lockPath, err := config.LockPath()
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			lockHeld, err := daemon.IsLockHeld(lockPath)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}

			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()
			counts, err := db.RecentRunCounts(cmd.Context(), nowUTC(application.Now).Add(-24*time.Hour))
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			healthStatus, issues, err := collectHealthWithBackends(cmd.Context(), db, application.Now, application.Backends)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			projectTriggers := map[string]int{}
			totalTriggers := 0
			projects := make([]model.ProjectRef, 0, len(settings.Projects))
			for _, project := range settings.Projects {
				projects = append(projects, project)
				cfg, err := config.LoadProjectConfig(project.Path)
				if err != nil {
					continue
				}
				projectTriggers[project.ID] = len(cfg.Triggers)
				totalTriggers += len(cfg.Triggers)
			}
			sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
			payload := map[string]any{
				"daemon_running": lockHeld,
				"projects":       projects,
				"trigger_counts": map[string]any{"total": totalTriggers, "by_project": projectTriggers},
				"run_counts_24h": counts,
				"health": map[string]any{
					"status":     healthStatus,
					"issueCount": len(issues),
				},
			}
			if jsonOutput {
				if err := textout.WriteJSON(cmd.OutOrStdout(), payload); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "daemon: %v\n", lockHeld)
			fmt.Fprintf(cmd.OutOrStdout(), "projects: %d\n", len(projects))
			fmt.Fprintf(cmd.OutOrStdout(), "triggers: %d\n", totalTriggers)
			fmt.Fprintf(cmd.OutOrStdout(), "runs last 24h: pending=%d running=%d completed=%d failed=%d\n", counts["pending"], counts["running"], counts["completed"], counts["failed"])
			fmt.Fprintf(cmd.OutOrStdout(), "health: %s (%d issues)\n", healthStatus, len(issues))
			for _, project := range projects {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\ttriggers=%d\n", project.ID, project.Path, projectTriggers[project.ID])
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	return cmd
}

func newHealthCmd(application *app.App) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "health",
		Short: "Show problems that need attention; exits 1 if there are any",
		Long: `Show problems that need attention, in every project: a daemon that stopped
checking, quarantined tasks, tasks that failed 3 or more times in 24 hours,
stuck runs, triggers with no tasks, low disk space. Exits 1 if there are any.
"auto watch docs" explains each type.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()
			status, issues, err := collectHealthWithBackends(cmd.Context(), db, application.Now, application.Backends)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if jsonOutput {
				if err := textout.WriteJSON(cmd.OutOrStdout(), map[string]any{"status": status, "issues": issues}); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "status: %s\n", status)
				for i := range issues {
					issue := &issues[i]
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", issue.Type, issue.ProjectID, issue.TaskID, issue.Message)
				}
			}
			if len(issues) > 0 {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	return cmd
}

func newCleanCmd(application *app.App) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Remove old worktrees and expired runs now",
		Long: `Do now the clean-up the daemon does at every check, in every project: remove the
worktrees of runs that ended over 24 hours ago, and delete runs and events older
than 7 days. A worktree with uncommitted changes is kept.

--force first stops every run in progress, in every project, and marks it failed
with the reason cancelled. Their worktrees go too, unless they hold uncommitted
changes.`,
		Example: `  auto watch clean

  # Stops every run on this machine
  auto watch clean --force`,
		RunE: func(cmd *cobra.Command, args []string) error {
			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()
			service := daemon.New(db, application.Backends, nil, application.Now, nil)
			// Honour git_timeout when the settings are valid; otherwise the
			// built-in default still bounds every git call clean makes.
			if watchSettings, err := config.ResolveSettings(application.Backends.Names()); err == nil {
				service.SetGitTimeout(watchSettings.GitTimeoutDuration())
			}
			if err := service.Clean(cmd.Context(), force); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if force {
				fmt.Fprintln(cmd.OutOrStdout(), "Forced cleanup completed.")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Expired worktree cleanup completed.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "first stop every run in progress, in every project")
	return cmd
}

// runTick runs one daemon tick and contains its failure: any error (a git or
// dispatch fault that Tick surfaces, or a store failure) is logged to stderr and
// recorded in the heartbeat's last_error, and the function returns normally so
// the start loop keeps running instead of exiting into a Restart=always crash
// loop. A heartbeat write failure is itself logged and never fatal.
func runTick(ctx context.Context, service *daemon.Service, hb *daemon.HeartbeatWriter, stderr io.Writer, now func() time.Time) {
	err := service.Tick(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "autowatch tick error: %v\n", err)
	}
	if hb != nil {
		if hbErr := hb.Record(nowUTC(now), err); hbErr != nil {
			fmt.Fprintf(stderr, "autowatch heartbeat write failed: %v\n", hbErr)
		}
	}
}

// newHeartbeatWriter returns the writer for heartbeat.json, or nil (logged to
// stderr) when its path cannot be resolved. A missing heartbeat is never fatal.
func newHeartbeatWriter(stderr io.Writer) *daemon.HeartbeatWriter {
	hbPath, err := config.HeartbeatPath()
	if err != nil {
		fmt.Fprintf(stderr, "autowatch heartbeat disabled: %v\n", err)
		return nil
	}
	return daemon.NewHeartbeatWriter(hbPath)
}

func collectHealth(ctx context.Context, db *store.Store, now func() time.Time) (string, []model.HealthIssue, error) {
	current := nowUTC(now)
	issues := []model.HealthIssue{}
	running, err := db.OldRunningRuns(ctx, current.Add(-2*time.Hour))
	if err != nil {
		return "", nil, err
	}
	for i := range running {
		issues = append(issues, model.HealthIssue{
			Type:      "old_running_run",
			Severity:  "warn",
			Message:   fmt.Sprintf("running for %s", current.Sub(running[i].StartedAt).Round(time.Minute)),
			ProjectID: running[i].ProjectID,
			TaskID:    running[i].TaskID,
			RunID:     running[i].ID,
		})
	}
	pending, err := db.OldPendingRuns(ctx, current.Add(-daemon.PendingStartTimeout))
	if err != nil {
		return "", nil, err
	}
	for i := range pending {
		issues = append(issues, model.HealthIssue{
			Type:      "old_pending_run",
			Severity:  "warn",
			Message:   fmt.Sprintf("pending for %s", current.Sub(pending[i].StartedAt).Round(time.Minute)),
			ProjectID: pending[i].ProjectID,
			TaskID:    pending[i].TaskID,
			RunID:     pending[i].ID,
		})
	}
	failedGroups, err := db.FailedRunGroups(ctx, current.Add(-24*time.Hour), 3)
	if err != nil {
		return "", nil, err
	}
	issues = append(issues, failedGroups...)
	dedupGroups, err := db.DedupSkipGroups(ctx, current.Add(-24*time.Hour), 3)
	if err != nil {
		return "", nil, err
	}
	issues = append(issues, dedupGroups...)
	quarantined, err := quarantineIssues(ctx, db)
	if err != nil {
		return "", nil, err
	}
	issues = append(issues, quarantined...)

	// stop_unconfirmed: a past-deadline run whose backend Stop could not be
	// confirmed is kept running (so no overlapping run starts) and flagged here
	// (AC-4) until Stop succeeds or the backend reports it gone.
	stopUnconfirmed, err := db.StopUnconfirmedRuns(ctx)
	if err != nil {
		return "", nil, err
	}
	for i := range stopUnconfirmed {
		issues = append(issues, model.HealthIssue{
			Type:      "stop_unconfirmed",
			Severity:  "warn",
			Message:   "past deadline; backend Stop not confirmed, run kept running",
			ProjectID: stopUnconfirmed[i].ProjectID,
			TaskID:    stopUnconfirmed[i].TaskID,
			RunID:     stopUnconfirmed[i].ID,
		})
	}

	// stale_heartbeat: the daemon writes heartbeat.json at the end of every tick.
	// A missing file, or a last_ok_tick_at that is missing or over 3 minutes old,
	// means no tick has succeeded recently — a wedged or dead daemon that
	// systemctl may still report active, so health is the source of truth.
	issues = append(issues, heartbeatIssues(current)...)

	issues = append(issues, triggerWithoutTasksIssues()...)

	// low_disk: a full disk is a past crash-loop cause (2026-10-23). Report the
	// free bytes on the filesystem holding ~/.auto/watch when under 1 GiB.
	if watchDir, wdErr := config.WatchDir(); wdErr == nil {
		if free, dfErr := diskFreeBytes(watchDir); dfErr == nil && free < oneGiB {
			issues = append(issues, model.HealthIssue{
				Type:     "low_disk",
				Severity: "warn",
				Message:  fmt.Sprintf("only %d bytes free on the filesystem holding %s (under 1 GiB)", free, watchDir),
			})
		}
	}

	status := "ok"
	if len(issues) > 0 {
		status = "warn"
	}
	return status, issues, nil
}

// collectHealthWithBackends is collectHealth plus the one check that needs the
// Backend registry: backend_unavailable, a running run whose Backend is not
// registered. The daemon can neither observe nor stop such a run; it holds its
// TaskDef until its deadline, when Reap fails it backend_unavailable.
func collectHealthWithBackends(ctx context.Context, db *store.Store, now func() time.Time, backends *backend.Registry) (string, []model.HealthIssue, error) {
	status, issues, err := collectHealth(ctx, db, now)
	if err != nil {
		return "", nil, err
	}
	running, err := db.ListRunsByStates(ctx, model.RunRunning)
	if err != nil {
		return "", nil, err
	}
	for i := range running {
		run := &running[i]
		if backends.Has(run.Backend) {
			continue
		}
		deadline := "its deadline"
		if run.DeadlineAt != nil {
			deadline = run.DeadlineAt.UTC().Format(time.RFC3339)
		}
		issues = append(issues, model.HealthIssue{
			Type:     "backend_unavailable",
			Severity: "warn",
			Message: fmt.Sprintf("run is on backend %q, which is not registered (registered: %s); it cannot be observed or stopped and blocks its TaskDef until %s. "+
				"Fix: restart the daemon with a build that includes that backend, or wait for the deadline (the task.cancel RPC frees the TaskDef sooner) and close any session left under that manager by hand",
				run.Backend, strings.Join(backends.Names(), ", "), deadline),
			ProjectID: run.ProjectID,
			TaskID:    run.TaskID,
			RunID:     run.ID,
		})
		status = "warn"
	}
	return status, issues, nil
}

const oneGiB = int64(1) << 30

// diskFreeBytes reports the bytes available to an unprivileged process on the
// filesystem holding path. It is a package var so tests can inject a low value
// without needing a real near-full filesystem.
var diskFreeBytes = statfsFreeBytes

func statfsFreeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	//nolint:gosec,unconvert // non-negative filesystem counters; Bsize is int64 on Linux but uint32 on darwin
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// heartbeatIssues reports a stale_heartbeat issue (with age and last_error) when
// the daemon heartbeat is missing, unreadable, has never recorded a successful
// tick, or recorded one too long ago. The rule itself is
// daemon.EvaluateHeartbeat, shared with `auto watch doctor`.
func heartbeatIssues(now time.Time) []model.HealthIssue {
	hbPath, err := config.HeartbeatPath()
	if err != nil {
		return nil
	}
	state := daemon.EvaluateHeartbeat(hbPath, now)
	if !state.Stale {
		return nil
	}
	return []model.HealthIssue{{Type: "stale_heartbeat", Severity: "warn", Message: state.Message}}
}

// triggerWithoutTasksIssues reports each Trigger that lists no TaskDefs, in
// every usable registered Project. A registry or project config that cannot be
// read is skipped: `auto watch doctor` reports those.
func triggerWithoutTasksIssues() []model.HealthIssue {
	path, err := config.ProjectsPath()
	if err != nil {
		return nil
	}
	registry, err := config.LoadGlobalConfig(path)
	if err != nil {
		return nil
	}
	usable, _ := config.UsableGlobalConfig(registry)
	var issues []model.HealthIssue
	for i := range usable.Projects {
		project := &usable.Projects[i]
		cfg, err := config.LoadProjectConfig(project.Path)
		if err != nil {
			continue
		}
		for _, triggerID := range config.TriggersWithoutTasks(cfg) {
			issues = append(issues, model.HealthIssue{
				Type:      "trigger_without_tasks",
				Severity:  "warn",
				Message:   fmt.Sprintf("trigger %s lists no tasks, so it does nothing; link one (run inside %s): %s", triggerID, project.Path, addTaskCommand(triggerID)),
				ProjectID: project.ID,
				TriggerID: triggerID,
			})
		}
	}
	return issues
}

func writePIDMetadata() error {
	pidPath, err := config.PIDPath()
	if err != nil {
		return err
	}
	autoDir, err := config.AutoDir()
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	payload := map[string]any{
		"pid":       os.Getpid(),
		"startedAt": time.Now().UTC().Format(time.RFC3339Nano),
		"hostId":    hostname,
		"hostPath":  filepath.Join(autoDir, "host.json"),
	}
	return textout.WriteJSONFile(pidPath, payload)
}

func writePIDMetadataWithAddrs(rpcAddr, hookAddr string) error {
	pidPath, err := config.PIDPath()
	if err != nil {
		return err
	}
	autoDir, err := config.AutoDir()
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	payload := map[string]any{
		"pid":       os.Getpid(),
		"startedAt": time.Now().UTC().Format(time.RFC3339Nano),
		"hostId":    hostname,
		"hostPath":  filepath.Join(autoDir, "host.json"),
		"rpcAddr":   rpcAddr,
		"hookAddr":  hookAddr,
	}
	return textout.WriteJSONFile(pidPath, payload)
}
