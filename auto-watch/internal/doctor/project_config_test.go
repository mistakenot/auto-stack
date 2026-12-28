package doctor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
)

// projectConfigCheck runs the project_config check on a repo whose
// project.json holds content.
func projectConfigCheck(t *testing.T, content string) (repoRoot string, check model.DoctorCheck) {
	t.Helper()
	repoRoot = t.TempDir()
	path := config.ProjectConfigPath(repoRoot)
	if err := config.EnsureProjectDir(repoRoot); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, content)
	check = checkProjectConfig(repoRoot, []string{"tmux"})
	if check.Name != "project_config" {
		t.Fatalf("check name = %q, want project_config", check.Name)
	}
	return repoRoot, check
}

func TestCheckProjectConfigWarnsOnTriggerWithoutTasks(t *testing.T) {
	_, check := projectConfigCheck(t, `{
  "id": "demo",
  "tasks": {"a": {"type": "bash", "command": "true"}},
  "triggers": {
    "z-empty": {"type": "cron", "when": "0 9 * * *"},
    "linked": {"type": "cron", "when": "0 9 * * *", "tasks": ["a"]},
    "empty": {"type": "cron", "when": "0 9 * * *", "tasks": []}
  }
}`)
	if check.Status != "warn" || !strings.Contains(check.Message, "empty, z-empty") || strings.Contains(check.Message, "linked") {
		t.Errorf("check = %+v, want a warning naming empty and z-empty", check)
	}
	if !strings.Contains(check.Remediation, "auto watch trigger add-task") {
		t.Errorf("remediation = %q, want the add-task command", check.Remediation)
	}
}

func TestCheckProjectConfigValid(t *testing.T) {
	repoRoot, check := projectConfigCheck(t, `{
  "id": "demo",
  "tasks": {"a": {"type": "bash", "command": "true"}},
  "triggers": {"t": {"type": "cron", "when": "0 9 * * *", "tasks": ["a"]}}
}`)
	if check.Status != "ok" || check.Message != filepath.Join(repoRoot, ".auto", "watch", "project.json") || check.Remediation != "" || check.Details != "" {
		t.Errorf("check = %+v, want ok naming the file", check)
	}
}
