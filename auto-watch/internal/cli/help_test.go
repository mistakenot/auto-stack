package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/testutil"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// These tests keep `auto watch` self-describing: an agent with only the binary
// must find every command, flag, config field and failure reason in its help.

// readOnlyCommands change nothing, so they need no example. Every other
// command must have one: a new command is assumed to change state.
var readOnlyCommands = []string{
	"quickstart", "docs", "task list", "trigger list", "status", "health", "doctor", "daemon status",
}

type namedCommand struct {
	path string // below `auto watch`, e.g. "task create"
	cmd  *cobra.Command
}

func newRoot() *cobra.Command { return cli.NewRootCmd(app.New(io.Discard, io.Discard)) }

func allCommands() []namedCommand {
	var out []namedCommand
	var walk func(prefix string, cmd *cobra.Command)
	walk = func(prefix string, cmd *cobra.Command) {
		for _, child := range cmd.Commands() {
			path := strings.TrimSpace(prefix + " " + child.Name())
			out = append(out, namedCommand{path, child})
			walk(path, child)
		}
	}
	walk("", newRoot())
	return out
}

func TestEveryCommandAndFlagIsDescribed(t *testing.T) {
	if strings.TrimSpace(newRoot().Long) == "" {
		t.Error("auto watch has no long description")
	}
	for _, c := range allCommands() {
		if strings.TrimSpace(c.cmd.Short) == "" || strings.TrimSpace(c.cmd.Long) == "" {
			t.Errorf("auto watch %s: needs a short and a long description", c.path)
		}
		c.cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if strings.TrimSpace(f.Usage) == "" {
				t.Errorf("auto watch %s --%s: no usage string", c.path, f.Name)
			}
		})
		if !c.cmd.HasSubCommands() && !slices.Contains(readOnlyCommands, c.path) && !strings.Contains(c.cmd.Example, "auto watch "+c.path) {
			t.Errorf("auto watch %s: needs an example that runs it", c.path)
		}
	}
}

func docsOutput(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	root := cli.NewRootCmd(app.New(&out, io.Discard))
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("auto watch %s: %v", strings.Join(args, " "), err)
	}
	return out.String()
}

// section returns the text under a heading, up to the next heading of the same
// or a higher level.
func section(t *testing.T, doc, heading string) string {
	t.Helper()
	_, rest, ok := strings.Cut(doc, "\n"+heading+"\n")
	if !ok {
		t.Fatalf("no heading %q", heading)
	}
	level := len(heading) - len(strings.TrimLeft(heading, "#"))
	next := regexp.MustCompile(fmt.Sprintf(`(?m)^#{1,%d} `, level)).FindStringIndex(rest)
	if next != nil {
		rest = rest[:next[0]]
	}
	return rest
}

// tableRow returns the cells of the row whose first cell is `name`.
func tableRow(table, name string) []string {
	for line := range strings.SplitSeq(table, "\n") {
		if !strings.HasPrefix(line, "| `"+name+"` |") {
			continue
		}
		var cells []string
		for cell := range strings.SplitSeq(strings.Trim(line, "|"), " | ") {
			cells = append(cells, strings.TrimSpace(cell))
		}
		return cells
	}
	return nil
}

func TestDocsDescribeEveryConfigField(t *testing.T) {
	doc := docsOutput(t, "docs")
	for heading, typ := range map[string]reflect.Type{
		"### Project":  reflect.TypeFor[model.ProjectConfig](),
		"### Task":     reflect.TypeFor[model.TaskDef](),
		"### Trigger":  reflect.TypeFor[model.TriggerDef](),
		"### Settings": reflect.TypeFor[config.Settings](),
	} {
		table := section(t, doc, heading)
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			cells := tableRow(table, name)
			if len(cells) != 5 {
				t.Errorf("auto watch docs, %s: field %q has %d cells, want field, type, default, rule and example", heading, name, len(cells))
				continue
			}
			for _, cell := range cells {
				if cell == "" {
					t.Errorf("auto watch docs, %s: field %q has an empty cell: %q", heading, name, cells)
				}
			}
		}
	}
}

func TestDocsAndHelpListEveryAllowedValue(t *testing.T) {
	doc := docsOutput(t, "docs")
	reasons := section(t, doc, "## Failure reasons")
	for _, reason := range daemon.FailureReasons {
		if cells := tableRow(reasons, reason); len(cells) != 3 || slices.Contains(cells, "") {
			t.Errorf("auto watch docs: failure reason %q needs a meaning and a next step, got %q", reason, cells)
		}
	}

	usage := func(path, flag string) string {
		for _, c := range allCommands() {
			if c.path == path {
				return c.cmd.Flags().Lookup(flag).Usage
			}
		}
		t.Fatalf("no command %q", path)
		return ""
	}
	states := []string{string(model.RunPending), string(model.RunRunning), string(model.RunCompleted), string(model.RunFailed)}
	for _, tc := range []struct {
		command, flag string
		values        []string
	}{
		{"run list", "state", states},
		{"run list", "reason", daemon.FailureReasons},
		{"trigger create", "type", model.TriggerTypes},
		{"task create", "backend", app.New(io.Discard, io.Discard).Backends.Names()},
		{"logs", "level", []string{"info", "warn", "error"}},
	} {
		for _, value := range tc.values {
			if !strings.Contains(usage(tc.command, tc.flag), value) {
				t.Errorf("auto watch %s --%s: usage does not list %q", tc.command, tc.flag, value)
			}
		}
	}
}

var fence = regexp.MustCompile("(?s)```(\\w+)\n(.*?)```")

func fencedBlocks(doc, language string) []string {
	var out []string
	for _, m := range fence.FindAllStringSubmatch(doc, -1) {
		if m[1] == language {
			out = append(out, m[2])
		}
	}
	return out
}

func TestDocumentedJSONIsValidConfig(t *testing.T) {
	backends := app.New(io.Discard, io.Discard).Backends.Names()
	strict := func(block string, into any) error {
		dec := json.NewDecoder(strings.NewReader(block))
		dec.DisallowUnknownFields()
		return dec.Decode(into)
	}
	for _, name := range []string{"docs", "quickstart"} {
		blocks := fencedBlocks(docsOutput(t, name), "json")
		if len(blocks) == 0 {
			t.Errorf("auto watch %s has no JSON example", name)
		}
		for _, block := range blocks {
			var errs []model.ValidationError
			var err error
			if strings.Contains(block, `"tasks"`) {
				var cfg model.ProjectConfig
				if err = strict(block, &cfg); err == nil {
					errs = config.ValidateProjectConfig(t.TempDir(), cfg, backends)
				}
			} else {
				var settings config.Settings
				if err = strict(block, &settings); err == nil {
					errs = config.ValidateSettings(settings, backends)
				}
			}
			if err != nil || len(errs) > 0 {
				t.Errorf("auto watch %s: JSON example is not valid config: %v %+v\n%s", name, err, errs, block)
			}
		}
	}
}

// shellWords splits one simple command line: quotes, and a trailing comment.
func shellWords(line string) []string {
	var words []string
	var word strings.Builder
	var quote rune
	started := false
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case r == '#' && !started:
			return words
		default:
			started = true
			word.WriteRune(r)
		}
	}
	if started {
		words = append(words, word.String())
	}
	return words
}

// commandsIn returns the arguments after `auto watch` of every such command in
// shell text, one command to a line or joined with &&.
func commandsIn(text string) [][]string {
	var out [][]string
	for line := range strings.SplitSeq(text, "\n") {
		for part := range strings.SplitSeq(line, "&&") {
			words := shellWords(part)
			if len(words) >= 2 && words[0] == "auto" && words[1] == "watch" {
				out = append(out, words[2:])
			}
		}
	}
	return out
}

func parseCommand(args []string) error {
	root := newRoot()
	cmd, rest, err := root.Find(args)
	if err != nil {
		return err
	}
	if cmd == root && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		return fmt.Errorf("unknown command %q", rest[0])
	}
	if cmd.HasSubCommands() && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		return fmt.Errorf("unknown command %q", rest[0])
	}
	cmd.InitDefaultHelpFlag()
	if err := cmd.ParseFlags(rest); err != nil {
		return err
	}
	return cmd.ValidateArgs(cmd.Flags().Args())
}

func TestDocumentedCommandsParse(t *testing.T) {
	texts := map[string]string{}
	for _, name := range []string{"docs", "quickstart"} {
		doc := docsOutput(t, name)
		texts[name] = strings.Join(fencedBlocks(doc, "bash"), "\n")
		// Commands inside prose, too. One that only names a command (`auto
		// watch run get`) may leave out its arguments.
		for _, m := range regexp.MustCompile("`auto watch ([^`]+)`").FindAllStringSubmatch(doc, -1) {
			if err := parseCommand(shellWords(m[1])); err != nil && !strings.Contains(err.Error(), "accepts ") {
				t.Errorf("auto watch %s mentions `auto watch %s`: %v", name, m[1], err)
			}
		}
	}
	for _, c := range allCommands() {
		texts[c.path+" --help"] = c.cmd.Example
	}
	total := 0
	for name, text := range texts {
		for _, args := range commandsIn(text) {
			total++
			if err := parseCommand(args); err != nil {
				t.Errorf("auto watch %s shows `auto watch %s`: %v", name, strings.Join(args, " "), err)
			}
		}
	}
	if total < 30 {
		t.Errorf("found only %d documented commands; the extraction is broken", total)
	}
}

// The quickstart's config commands work, in order, from a new repo, and leave
// a valid config at every step.
func TestQuickstartConfigCommandsWork(t *testing.T) {
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("my-project")
	mustCLI(t, env, repoRoot, "init")
	ran := 0
	for _, args := range commandsIn(strings.Join(fencedBlocks(docsOutput(t, "quickstart"), "bash"), "\n")) {
		if len(args) < 2 || (args[0] != "task" && args[0] != "trigger") || args[1] == "run" || args[1] == "unquarantine" {
			continue
		}
		mustCLI(t, env, repoRoot, args...)
		mustCLI(t, env, repoRoot, "task", "list")
		mustCLI(t, env, repoRoot, "trigger", "list")
		ran++
	}
	if ran < 6 {
		t.Errorf("ran only %d quickstart commands", ran)
	}
}

// A failed run in text mode says what to do next.
func TestRunGetTextShowsNextStep(t *testing.T) {
	f := seedRuns(t)
	stdout, stderr, code := f.env.RunCLI(f.env.Home, "run", "list", "--state", "failed")
	if code != 0 {
		t.Fatal(stderr)
	}
	var rows []struct {
		ID     int64   `json:"id"`
		Reason *string `json:"failure_reason"`
	}
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || len(rows) == 0 {
		t.Fatalf("no failed runs seeded: %v %s", err, stdout)
	}
	for _, row := range rows {
		text := mustCLI(t, f.env, f.env.Home, "run", "get", "--text", strconv.FormatInt(row.ID, 10))
		if has := strings.Contains(text, "\nnext_step: "); has != (row.Reason != nil) {
			t.Errorf("run %d (reason %v): next_step shown = %v\n%s", row.ID, row.Reason, has, text)
		}
	}
}

// The help texts of single commands state these defaults in words. Changing
// one means changing the text: search internal/cli for the old value.
func TestDefaultsStatedInHelpText(t *testing.T) {
	for name, ok := range map[string]bool{
		"runs and events are kept 7 days":       daemon.DefaultRetentionDays == 7,
		"worktrees are kept 24 hours":           daemon.WorktreeTTL == 24*time.Hour,
		"quarantine after 8 failures":           daemon.DefaultQuarantineAfter == 8,
		"the daemon checks once a minute":       daemon.TickInterval == time.Minute,
		"PATH of the service (daemon install)":  strings.Contains(docsOutput(t, "docs"), "~/.local/bin:/usr/local/bin:/usr/bin:/bin"),
		"a run times out after 2 hours (usage)": strings.Contains(docsOutput(t, "docs"), "(default 2h)"),
	} {
		if !ok {
			t.Errorf("no longer true: %s", name)
		}
	}
}

// Claude's Bash tool shows about 30,000 characters of output. Past that an
// agent gets a preview of the reference instead of the reference.
func TestDocsFitInOneToolResult(t *testing.T) {
	const limit = 30_000
	if n := len(docsOutput(t, "docs")); n > limit {
		t.Errorf("auto watch docs prints %d bytes, over %d: an agent cannot read it in one go", n, limit)
	}
}

// Startup is what `run get` shows of a claude run's beginning: the docs and the
// command's help name each part, and the file that follows the run live.
func TestDocsCoverAClaudeRunsRecord(t *testing.T) {
	texts := map[string]string{
		"auto watch docs":           docsOutput(t, "docs"),
		"auto watch run get --help": docsOutput(t, "run", "get", "--help"),
	}
	want := []string{"startup", runner.StreamFile}
	for field := range reflect.TypeFor[runner.Startup]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		want = append(want, name)
	}
	for source, text := range texts {
		for _, name := range want {
			if !strings.Contains(text, name) {
				t.Errorf("%s does not mention %s", source, name)
			}
		}
	}
}
