package cli

import (
	_ "embed"
	"fmt"
	"io"
	"reflect"
	"strings"
	"text/template"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/spf13/cobra"
)

//go:embed quickstart.md.tmpl
var quickstartTemplate string

//go:embed docs.md.tmpl
var docsTemplate string

// fieldHelp documents one config field. Its name and type come from the struct,
// so only what the struct cannot say is written here.
type fieldHelp struct {
	Default string
	Rule    string
	Example string
}

const idFieldRule = "Lowercase letters, digits and single hyphens."

var projectFieldHelp = map[string]fieldHelp{
	"id":       {"the folder name, set by `auto watch init`", idFieldRule + " Unique on this machine.", "`\"my-project\"`"},
	"tasks":    {"`{}`", "Task id to task. Ids: lowercase letters, digits and single hyphens.", "`{\"triage-prs\": {...}}`"},
	"triggers": {"`{}`", "Trigger id to trigger. Ids: lowercase letters, digits and single hyphens.", "`{\"nightly\": {...}}`"},
}

var taskFieldHelp = map[string]fieldHelp{
	"type":     {"required", "One of: " + strings.Join(model.TaskTypes, ", ") + ".", "`\"claude\"`"},
	"command":  {"required for bash", "The shell command, run with `bash -lc`. Not allowed on a claude task.", "`\"auto etl run\"`"},
	"prompt":   {"required for claude", "The prompt, or a skill to run. Not allowed on a bash task.", "`\"/triage-prs\"`"},
	"backend":  {"`default_backend` in settings.json, else `" + model.DefaultBackend + "`", "A registered backend; see Backends below.", "`\"tmux\"`"},
	"timeout":  {"`\"" + shortDuration(daemon.DefaultRunTimeout) + "\"`", "A duration above zero, in h, m and s. At the first check past it a run is stopped and fails with `timed_out`. A change applies to new runs only.", "`\"30m\"`"},
	"readonly": {"`false`", "Claude tasks only. Runs in the main checkout, which it cannot change; see Read-only tasks below.", "`true`"},
	"writable": {"`[]`", "Only with `readonly`. Folders in the repo it may write to, written plainly (`docs`, not `./docs/`), no repeats. Not a file, a glob, `.git` or the repo root.", "`[\".beads\", \"docs/reports\"]`"},
}

var triggerFieldHelp = map[string]fieldHelp{
	"type":                   {"required", "One of: " + strings.Join(model.TriggerTypes, ", ") + ".", "`\"cron\"`"},
	"when":                   {"required for cron", "Minute, hour, day of month, month, day of week, in this machine's local time. Shortcuts such as `@daily` are not accepted.", "`\"0 9 * * 1-5\"`"},
	"glob":                   {"required for file_created", "A path pattern from the repo root, with no leading `/` or `./`. `**` matches any depth.", "`\"docs/**/*.md\"`"},
	"tasks":                  {"`[]`", "Ids of tasks in this file, no repeats. With none, the trigger does nothing.", "`[\"triage-prs\"]`"},
	"onlyIfBranchHasChanged": {"not set", "cron only. A local branch; see When triggers fire.", "`\"main\"`"},
}

var settingsFieldHelp = map[string]fieldHelp{
	"default_backend":           {"`\"" + model.DefaultBackend + "\"`", "A registered backend, used by tasks that name none.", "`\"tmux\"`"},
	"quarantine_after_failures": {fmt.Sprintf("`%d`", daemon.DefaultQuarantineAfter), "1 or more. A task that fails this often without a success stops firing.", "`5`"},
	"git_timeout":               {"`\"" + shortDuration(config.DefaultGitTimeout) + "\"`", "A duration above zero. A git command the daemon runs is stopped after this long.", "`\"2m\"`"},
}

// fieldTable renders one row per JSON field of typ, in struct order.
func fieldTable(typ reflect.Type, help map[string]fieldHelp) string {
	var b strings.Builder
	b.WriteString("| Field | Type | Default | Rule | Example |\n|---|---|---|---|---|\n")
	for field := range typ.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		h := help[name]
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n", name, jsonType(field.Type), h.Default, h.Rule, h.Example)
	}
	return b.String()
}

func jsonType(typ reflect.Type) string {
	switch typ.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.Int:
		return "integer"
	case reflect.Slice:
		return "list of " + jsonType(typ.Elem()) + "s"
	case reflect.Map, reflect.Struct:
		return "object"
	default:
		return typ.Kind().String()
	}
}

// shortDuration prints 2h0m0s as 2h, the way a person writes it.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// commandName is a command's path as a user types it. The watch root is
// mounted under `auto`, or stands alone in tests; either way it is `auto watch`.
func commandName(watch, cmd *cobra.Command) string {
	return "auto watch" + strings.TrimPrefix(cmd.CommandPath(), watch.CommandPath())
}

// walkCommands calls visit for every visible command below watch, parents
// before children.
func walkCommands(watch *cobra.Command, visit func(name string, cmd *cobra.Command)) {
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, child := range cmd.Commands() {
			if !child.IsAvailableCommand() || child.Name() == "completion" {
				continue
			}
			visit(commandName(watch, child), child)
			walk(child)
		}
	}
	walk(watch)
}

// commandReference is every command's own help, so the docs cannot disagree
// with --help. It leaves out the examples to stay readable in one tool result.
func commandReference(watch *cobra.Command) string {
	var b strings.Builder
	walkCommands(watch, func(name string, cmd *cobra.Command) {
		if cmd.HasSubCommands() || cmd.Name() == "docs" || cmd.Name() == "quickstart" {
			return // groups only point at their commands; the guides, at each other
		}
		args := strings.TrimPrefix(cmd.Use, cmd.Name())
		fmt.Fprintf(&b, "### %s%s\n\n%s\n\n", name, args, strings.TrimSpace(cmd.Long))
		if flags := flagUsages(cmd); flags != "" {
			fmt.Fprintf(&b, "```text\n%s\n```\n\n", flags)
		}
	})
	return strings.TrimSpace(b.String())
}

// flagUsages lists the command's own flags, one per line without the column
// padding of --help. It leaves out --help, and --text and --json, which the docs
// list in one place.
func flagUsages(cmd *cobra.Command) string {
	for _, name := range []string{"help", "text", "json"} {
		if flag := cmd.LocalFlags().Lookup(name); flag != nil {
			flag.Hidden = true
		}
	}
	var b strings.Builder
	for line := range strings.Lines(cmd.LocalFlags().FlagUsages()) {
		flag, usage, _ := strings.Cut(strings.TrimSpace(line), "   ")
		fmt.Fprintf(&b, "%s  %s\n", flag, strings.TrimSpace(usage))
	}
	return strings.TrimSpace(b.String())
}

// commandsWithFlag lists the commands that have the given output flag, which is
// what says whether text or JSON is their default.
func commandsWithFlag(watch *cobra.Command, flag string) string {
	var names []string
	walkCommands(watch, func(name string, cmd *cobra.Command) {
		if cmd.LocalFlags().Lookup(flag) != nil {
			names = append(names, "`"+strings.TrimPrefix(name, "auto watch ")+"`")
		}
	})
	return strings.Join(names, ", ")
}

func failureReasonTable() string {
	var b strings.Builder
	b.WriteString("| Reason | Meaning | What to do |\n|---|---|---|\n")
	for _, reason := range daemon.FailureReasons {
		h := failureReasonHelp[reason]
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", reason, h.Meaning, h.Next)
	}
	return b.String()
}

// renderHelp fills a help template. The defaults, limits and allowed values in
// it come from the code that enforces them.
func renderHelp(w io.Writer, name, text string, watch *cobra.Command, application *app.App) error {
	tpl, err := template.New(name).Option("missingkey=error").Parse(text)
	if err != nil {
		return err
	}
	return tpl.Execute(w, map[string]any{
		"Backends":          strings.Join(application.Backends.Names(), ", "),
		"Commands":          commandReference(watch),
		"FailureReasons":    failureReasonTable(),
		"JSONCommands":      commandsWithFlag(watch, "text"),
		"PendingTimeout":    fmt.Sprintf("%d minutes", int(daemon.PendingStartTimeout.Minutes())),
		"ProjectFields":     fieldTable(reflect.TypeFor[model.ProjectConfig](), projectFieldHelp),
		"QuarantineAfter":   daemon.DefaultQuarantineAfter,
		"QuarantineReasons": strings.Join(daemon.QuarantineReasons(), ", "),
		"RetentionDays":     daemon.DefaultRetentionDays,
		"SettingsFields":    fieldTable(reflect.TypeFor[config.Settings](), settingsFieldHelp),
		"StreamFile":        runner.StreamFile,
		"TaskFields":        fieldTable(reflect.TypeFor[model.TaskDef](), taskFieldHelp),
		"TextCommands":      commandsWithFlag(watch, "json"),
		"TriggerFields":     fieldTable(reflect.TypeFor[model.TriggerDef](), triggerFieldHelp),
	})
}

func newDocsCmd(application *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "docs",
		Short: "Print the full reference: every field, setting, failure reason and command",
		Long: `Print the full reference as Markdown, in one output: every field of
project.json and settings.json, how each kind of run works, when triggers fire,
every failure reason and health issue with what to do about it, exit codes, and
every command. For a short guide use "auto watch quickstart".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return renderHelp(cmd.OutOrStdout(), "docs", docsTemplate, cmd.Parent(), application)
		},
	}
}

func newQuickstartCmd(application *app.App) *cobra.Command {
	return &cobra.Command{
		Use:   "quickstart",
		Short: "Print a short guide: create, test, schedule, debug, change and remove a task",
		Long: `Print a short guide as Markdown: choose how a task runs, create it, test it,
schedule it, confirm it ran, debug a failure, then change, pause or remove it.
For every setting use "auto watch docs".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return renderHelp(cmd.OutOrStdout(), "quickstart", quickstartTemplate, cmd.Parent(), application)
		},
	}
}
