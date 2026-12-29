package cli

import (
	"fmt"
	"strings"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/daemoninstall"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/spf13/cobra"
)

func newDaemonCmd(application *app.App) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Install the daemon as a background service, restart it, or show its state",
		Long: `Install the daemon as a background service (systemd, Linux), restart it, or show
the state of the service. Without --system every command here acts on your own
user's service and needs no sudo.`,
	}
	cmd.AddCommand(
		newDaemonInstallCmd(application),
		newDaemonRestartCmd(application),
		newDaemonStatusCmd(application),
	)
	return cmd
}

func newDaemonInstallCmd(application *app.App) *cobra.Command {
	var opts daemoninstall.InstallOptions
	var system bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install the background service, or update it",
		Long: `Install the daemon as a background service for this user, and start it. No sudo.
Run "auto watch init" in a project first, or the daemon cannot start.
Safe to repeat. It writes ~/.config/systemd/user/autowatch.service. If the
service was already running and an option changed, run "auto watch daemon
restart" to apply it.

Runs get the service's PATH, not your shell's. If tasks need programs from other
folders, set --path-env.

It also asks the system to keep the service running after you log out, and warns
if that is refused.`,
		Example: `  auto watch daemon install
  auto watch daemon install --path-env "$HOME/.local/bin:$HOME/go/bin:/usr/local/bin:/usr/bin:/bin"

  # See what it would do
  auto watch daemon install --dry-run`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Scope = scopeFor(system)
			manager := daemoninstall.NewManager(application.Runner)
			result, err := manager.Install(cmd.Context(), &opts)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if opts.PrintUnit {
				fmt.Fprint(cmd.OutOrStdout(), result.Unit)
				return nil
			}
			if opts.DryRun {
				fmt.Fprintf(cmd.OutOrStdout(), "service: %s\n", result.Spec.ServiceName)
				fmt.Fprintf(cmd.OutOrStdout(), "unit path: %s\n", result.Spec.UnitPath)
				fmt.Fprintf(cmd.OutOrStdout(), "runtime user: %s\n", result.Spec.RuntimeUser)
				fmt.Fprintf(cmd.OutOrStdout(), "planned actions:\n")
				for _, action := range result.PlannedActions {
					fmt.Fprintf(cmd.OutOrStdout(), "- %s\n", action)
				}
				fmt.Fprintln(cmd.OutOrStdout())
				fmt.Fprint(cmd.OutOrStdout(), result.Unit)
				return nil
			}

			action := "created"
			if result.ExistingUnit && result.Changed {
				action = "updated"
			}
			if !result.Changed {
				action = "unchanged"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "service: %s\n", result.Spec.ServiceName)
			fmt.Fprintf(cmd.OutOrStdout(), "unit path: %s\n", result.Spec.UnitPath)
			fmt.Fprintf(cmd.OutOrStdout(), "runtime user: %s\n", result.Spec.RuntimeUser)
			fmt.Fprintf(cmd.OutOrStdout(), "unit state: %s\n", action)
			if len(result.CompletedActions) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "systemctl actions: %s\n", strings.Join(result.CompletedActions, ", "))
			}
			for _, warning := range result.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "next:")
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", statusHint(opts.Scope, result.Spec.ServiceName))
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", journalHint(opts.Scope, result.Spec.ServiceName))
			fmt.Fprintln(cmd.OutOrStdout(), "auto watch daemon status")
			fmt.Fprintln(cmd.OutOrStdout(), "auto watch status")
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.ServiceName, "service-name", "", "name of the service (default autowatch)")
	cmd.Flags().StringVar(&opts.RuntimeUser, "user", "", "user the service runs as; not root (default: you)")
	cmd.Flags().StringVar(&opts.HomeDir, "home", "", "that user's home folder, which holds ~/.auto (default: from the system)")
	cmd.Flags().StringVar(&opts.WorkingDir, "working-dir", "", "folder the service starts in (default: the home folder)")
	cmd.Flags().StringVar(&opts.BinPath, "bin", "", "absolute path of the auto binary (default ~/.local/bin/auto)")
	cmd.Flags().StringVar(&opts.PathEnv, "path-env", "", "PATH for the service and its runs (default ~/.local/bin:/usr/local/bin:/usr/bin:/bin)")
	cmd.Flags().BoolVar(&system, "system", false, "install for the whole machine, in /etc/systemd/system; needs root. For machines with no login session")
	cmd.Flags().BoolVar(&opts.Enable, "enable", true, "start the service at boot; --enable=false to not")
	cmd.Flags().BoolVar(&opts.Start, "start", true, "start the service now; --start=false to not")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "show the service file and what would be done, and change nothing")
	cmd.Flags().BoolVar(&opts.PrintUnit, "print-unit", false, "print only the service file, and change nothing")
	cmd.MarkFlagsMutuallyExclusive("dry-run", "print-unit")
	return cmd
}

func newDaemonRestartCmd(application *app.App) *cobra.Command {
	var opts daemoninstall.RestartOptions
	var system bool
	cmd := &cobra.Command{
		Use:   "restart",
		Short: "Restart the background service",
		Long: `Restart the background service. Needed after you change
~/.auto/watch/settings.json; not after a change to project.json. Fails if the
service is not running.

Under tmux this can end runs in progress: a tmux server the daemon started stops
with it. Those runs fail with the reason session_lost.`,
		Example: `  auto watch daemon restart`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Scope = scopeFor(system)
			manager := daemoninstall.NewManager(application.Runner)
			result, err := manager.Restart(cmd.Context(), opts)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "service: %s\n", result.ServiceName)
			fmt.Fprintf(cmd.OutOrStdout(), "unit path: %s\n", result.UnitPath)
			fmt.Fprintf(cmd.OutOrStdout(), "action: %s try-restart %s\n", systemctlCmd(opts.Scope), result.ServiceName)
			fmt.Fprintf(cmd.OutOrStdout(), "next: %s\n", statusHint(opts.Scope, result.ServiceName))
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.ServiceName, "service-name", "", "name of the service (default autowatch)")
	cmd.Flags().BoolVar(&system, "system", false, "act on the service installed with --system")
	return cmd
}

func newDaemonStatusCmd(application *app.App) *cobra.Command {
	var opts daemoninstall.StatusOptions
	var jsonOutput bool
	var system bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show whether the background service is installed and running",
		Long: `Show whether the background service is installed, enabled and running, and what
the daemon reports about itself. For a daemon started by hand with
"auto watch start", use "auto watch status".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Scope = scopeFor(system)
			manager := daemoninstall.NewManager(application.Runner)
			result, err := manager.Status(cmd.Context(), opts)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if jsonOutput {
				if err := textout.WriteJSON(cmd.OutOrStdout(), result); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}

			fmt.Fprintf(cmd.OutOrStdout(), "daemon installed: %s\n", yesNo(result.Daemon.Installed))
			fmt.Fprintf(cmd.OutOrStdout(), "daemon enabled: %s\n", yesNo(result.Daemon.Enabled))
			fmt.Fprintf(cmd.OutOrStdout(), "daemon running: %s\n", yesNo(result.Daemon.Running))
			fmt.Fprintf(cmd.OutOrStdout(), "service manager: %s\n", result.Daemon.Manager)
			if result.Daemon.User != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "runtime user: %s\n", result.Daemon.User)
			}
			if result.Runtime != nil {
				if value, ok := result.Runtime["daemon_running"].(bool); ok {
					fmt.Fprintf(cmd.OutOrStdout(), "runtime daemon: %s\n", yesNo(value))
				}
				if projects, ok := projectCount(result.Runtime["projects"]); ok {
					fmt.Fprintf(cmd.OutOrStdout(), "runtime projects: %d\n", projects)
				}
				if triggerCounts, ok := result.Runtime["trigger_counts"].(map[string]any); ok {
					if total, ok := asInt(triggerCounts["total"]); ok {
						fmt.Fprintf(cmd.OutOrStdout(), "runtime triggers: %d\n", total)
					}
				}
				if health, ok := result.Runtime["health"].(map[string]any); ok {
					status, _ := health["status"].(string)
					issues, _ := asInt(health["issueCount"])
					if status != "" {
						fmt.Fprintf(cmd.OutOrStdout(), "runtime health: %s (%d issues)\n", status, issues)
					}
				}
			}
			if result.RuntimeWarning != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "runtime warning: %s\n", result.RuntimeWarning)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.ServiceName, "service-name", "", "name of the service (default autowatch)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	cmd.Flags().BoolVar(&system, "system", false, "show the service installed with --system")
	return cmd
}

// scopeFor maps the --system flag to a daemoninstall.Scope. Omitting --system
// selects the no-sudo user scope (the default).
func scopeFor(system bool) daemoninstall.Scope {
	if system {
		return daemoninstall.ScopeSystem
	}
	return daemoninstall.ScopeUser
}

// systemctlCmd renders the systemctl invocation prefix for a scope: system
// units use "sudo systemctl"; user units use "systemctl --user" (no sudo).
func systemctlCmd(scope daemoninstall.Scope) string {
	if scope == daemoninstall.ScopeSystem {
		return "sudo systemctl"
	}
	return "systemctl --user"
}

// statusHint returns the scope-aware "check status" command to print after an
// install/restart.
func statusHint(scope daemoninstall.Scope, serviceName string) string {
	return fmt.Sprintf("%s status %s", systemctlCmd(scope), serviceName)
}

// journalHint returns the scope-aware journalctl follow command. User units use
// journalctl --user-unit; system units use journalctl -u.
func journalHint(scope daemoninstall.Scope, serviceName string) string {
	if scope == daemoninstall.ScopeSystem {
		return fmt.Sprintf("journalctl -u %s -f", serviceName)
	}
	return fmt.Sprintf("journalctl --user-unit %s -f", serviceName)
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func asInt(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	default:
		return 0, false
	}
}

func projectCount(value any) (int, bool) {
	if count, ok := asInt(value); ok {
		return count, true
	}
	switch typed := value.(type) {
	case []any:
		return len(typed), true
	default:
		return 0, false
	}
}
