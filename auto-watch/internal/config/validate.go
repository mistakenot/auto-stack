package config

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/robfig/cron/v3"
)

// idRule says what idPattern accepts, for error messages.
const idRule = "must be lowercase letters, digits and single hyphens, e.g. triage-prs (^[a-z0-9]+(?:-[a-z0-9]+)*$)"

var (
	idPattern  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
)

// ValidateGlobalConfig validates the project registry. It lives in global.go,
// delegating to the shared registry validator.

// ValidateProjectConfig validates a project config. backends is the set of
// registered Backend names (from the Backend registry), threaded through so a
// TaskDef's backend can be checked against what is actually registered.
// repoRoot is the Project's checkout, which a TaskDef's writable folders are
// resolved against.
func ValidateProjectConfig(repoRoot string, cfg model.ProjectConfig, backends []string) []model.ValidationError {
	errs := []model.ValidationError{}
	if !idPattern.MatchString(cfg.ID) {
		errs = append(errs, model.ValidationError{
			Code:    "invalid_project_id",
			Path:    "$.id",
			Field:   "id",
			Message: "project id " + idRule,
			Value:   cfg.ID,
		})
	}
	taskIDs := map[string]struct{}{}
	taskNames := make([]string, 0, len(cfg.Tasks))
	for id := range cfg.Tasks {
		taskNames = append(taskNames, id)
	}
	sort.Strings(taskNames)
	for _, id := range taskNames {
		taskIDs[id] = struct{}{}
		errs = append(errs, ValidateTaskEntry(repoRoot, id, cfg.Tasks[id], backends)...)
	}
	triggerNames := make([]string, 0, len(cfg.Triggers))
	for id := range cfg.Triggers {
		triggerNames = append(triggerNames, id)
	}
	sort.Strings(triggerNames)
	for _, id := range triggerNames {
		trig := cfg.Triggers[id]
		errs = append(errs, ValidateTriggerEntry(id, &trig, taskIDs)...)
	}
	return errs
}

// ValidateTaskEntry validates one TaskDef. backends is the set of registered
// Backend names; a non-empty def.Backend not among them is an unknown_backend
// error. An empty def.Backend is always valid (it means the default Backend).
// repoRoot is the Project's checkout, which def.Writable is resolved against.
func ValidateTaskEntry(repoRoot, id string, def model.TaskDef, backends []string) []model.ValidationError {
	errs := []model.ValidationError{}
	path := "$.tasks." + id
	if !idPattern.MatchString(id) {
		errs = append(errs, model.ValidationError{
			Code:    "invalid_task_id",
			Path:    path,
			Field:   "id",
			Message: "task id " + idRule,
			Value:   id,
		})
	}
	if backendName := strings.TrimSpace(def.Backend); backendName != "" {
		if !slices.Contains(backends, backendName) {
			registered := append([]string(nil), backends...)
			sort.Strings(registered)
			errs = append(errs, model.ValidationError{
				Code:    "unknown_backend",
				Path:    path + ".backend",
				Field:   "backend",
				Message: "unknown backend; registered backends: " + strings.Join(registered, ", "),
				Value:   def.Backend,
			})
		}
	}
	if timeout := strings.TrimSpace(def.Timeout); timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err != nil || d <= 0 {
			errs = append(errs, model.ValidationError{
				Code:    "invalid_timeout",
				Path:    path + ".timeout",
				Field:   "timeout",
				Message: "timeout must be a positive Go duration (e.g. 30m, 2h)",
				Value:   def.Timeout,
			})
		}
	}
	errs = append(errs, validateReadonly(repoRoot, path, &def)...)
	switch def.Type {
	case "bash":
		if strings.TrimSpace(def.Command) == "" {
			errs = append(errs, model.ValidationError{
				Code:    "missing_task_command",
				Path:    path,
				Field:   "command",
				Message: "bash tasks require command; set it to the shell command to run",
			})
		}
		if strings.TrimSpace(def.Prompt) != "" {
			errs = append(errs, model.ValidationError{
				Code:    "unexpected_task_prompt",
				Path:    path,
				Field:   "prompt",
				Message: "bash tasks must not set prompt; remove it, or set type to claude",
				Value:   def.Prompt,
			})
		}
	case "claude":
		if strings.TrimSpace(def.Prompt) == "" {
			errs = append(errs, model.ValidationError{
				Code:    "missing_task_prompt",
				Path:    path,
				Field:   "prompt",
				Message: "claude tasks require prompt; set it to the text or skill to give Claude",
			})
		}
		if strings.TrimSpace(def.Command) != "" {
			errs = append(errs, model.ValidationError{
				Code:    "unexpected_task_command",
				Path:    path,
				Field:   "command",
				Message: "claude tasks must not set command; remove it, or set type to bash",
				Value:   def.Command,
			})
		}
	default:
		errs = append(errs, model.ValidationError{
			Code:    "invalid_task_type",
			Path:    path,
			Field:   "type",
			Message: "task type must be " + strings.Join(model.TaskTypes, " or "),
			Value:   def.Type,
		})
	}
	return errs
}

func ValidateTriggerEntry(id string, def *model.TriggerDef, tasks map[string]struct{}) []model.ValidationError {
	errs := []model.ValidationError{}
	path := "$.triggers." + id
	if !idPattern.MatchString(id) {
		errs = append(errs, model.ValidationError{
			Code:    "invalid_trigger_id",
			Path:    path,
			Field:   "id",
			Message: "trigger id " + idRule,
			Value:   id,
		})
	}
	switch def.Type {
	case "cron":
		if _, err := ParseCron(def.When); err != nil {
			errs = append(errs, model.ValidationError{
				Code:    "invalid_cron",
				Path:    path,
				Field:   "when",
				Message: fmt.Sprintf("cron triggers need when, a valid 5-field cron expression such as \"0 9 * * 1-5\" (%v)", err),
				Value:   def.When,
			})
		}
	case "file_created":
		if strings.TrimSpace(def.Glob) == "" {
			errs = append(errs, model.ValidationError{
				Code:    "missing_trigger_glob",
				Path:    path,
				Field:   "glob",
				Message: "file_created triggers require glob, a path pattern from the repo root such as docs/**/*.md",
			})
		} else if _, err := filepath.Match(def.Glob, ""); err != nil {
			errs = append(errs, model.ValidationError{
				Code:    "invalid_trigger_glob",
				Path:    path,
				Field:   "glob",
				Message: fmt.Sprintf("glob is not a valid pattern (%v); use one such as docs/**/*.md", err),
				Value:   def.Glob,
			})
		}
	default:
		errs = append(errs, model.ValidationError{
			Code:    "invalid_trigger_type",
			Path:    path,
			Field:   "type",
			Message: "trigger type must be " + strings.Join(model.TriggerTypes, " or "),
			Value:   def.Type,
		})
	}
	seenTasks := map[string]struct{}{}
	for i, taskID := range def.Tasks {
		taskPath := fmt.Sprintf("%s.tasks[%d]", path, i)
		if _, ok := tasks[taskID]; !ok {
			errs = append(errs, model.ValidationError{
				Code:    "unknown_task_reference",
				Path:    taskPath,
				Field:   "tasks",
				Message: fmt.Sprintf("trigger references an unknown task; define task %s, or remove it from this list", taskID),
				Value:   taskID,
			})
		}
		if _, ok := seenTasks[taskID]; ok {
			errs = append(errs, model.ValidationError{
				Code:    "duplicate_task_reference",
				Path:    taskPath,
				Field:   "tasks",
				Message: "trigger lists this task more than once; remove the repeat",
				Value:   taskID,
			})
		}
		seenTasks[taskID] = struct{}{}
	}
	if branch := strings.TrimSpace(def.OnlyIfBranchChanged); branch != "" {
		if err := ValidateBranchName(branch); err != nil {
			errs = append(errs, model.ValidationError{
				Code:    "invalid_branch_name",
				Path:    path,
				Field:   "onlyIfBranchHasChanged",
				Message: "branch name is invalid; use the name of a local branch, e.g. main",
				Value:   branch,
			})
		}
	}
	return errs
}

func ParseCron(expr string) (cron.Schedule, error) {
	return cronParser.Parse(strings.TrimSpace(expr))
}

func ValidateBranchName(branch string) error {
	cmd := exec.Command("git", "check-ref-format", "--branch", strings.TrimSpace(branch))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
