package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	sharedconfig "github.com/mistakenot/auto-shared/config"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemoninstall"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
)

func Run(ctx context.Context, cwd string, backends []string) (string, []model.DoctorCheck) {
	checks := []model.DoctorCheck{
		checkTmux(ctx),
		checkClaude(),
		checkGit(ctx),
		checkSettings(),
		checkWatchSettings(backends),
		checkDaemonUnit(),
		checkHostConfig(),
	}
	if repoRoot, err := gitx.FindRepoRoot(ctx, cwd); err == nil {
		checks = append(checks, checkProjectConfig(repoRoot, backends))
	}
	status := "ok"
	for _, check := range checks {
		if check.Status == "fail" {
			status = "fail"
			break
		}
	}
	return status, checks
}

func HasFailures(checks []model.DoctorCheck) bool {
	for _, check := range checks {
		if check.Status == "fail" {
			return true
		}
	}
	return false
}

// fatalCheckNames are the checks whose failure must stop `auto watch start`.
// Everything else (tmux, claude, git, daemon_unit, project_config) is a
// non-fatal warning: a bad project config only skips that Project (the tick
// validates each TaskDef per entry), and tmux/claude only matter for the task
// types that use them. The store open/migrate is the other fatal condition and
// is checked separately by the caller (openStore), not here.
var fatalCheckNames = map[string]bool{
	"settings":    true,
	"host_config": true,
}

// Preflight runs the daemon's startup checks and reports whether any FATAL check
// failed (settings dir or host config). The caller prints every non-ok check as
// a warning and exits only when fatalFailed is true, so a missing tmux/claude or
// an invalid Project config no longer crash-loops the daemon. `auto watch
// doctor` keeps its own all-checks exit semantics via Run/HasFailures.
func Preflight(ctx context.Context, cwd string, backends []string) (checks []model.DoctorCheck, fatalFailed bool) {
	_, checks = Run(ctx, cwd, backends)
	for _, check := range checks {
		if check.Status == "fail" && fatalCheckNames[check.Name] {
			fatalFailed = true
		}
	}
	return checks, fatalFailed
}

func checkTmux(ctx context.Context) model.DoctorCheck {
	cmd := exec.CommandContext(ctx, "tmux", "-V")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return model.DoctorCheck{
			Name:        "tmux",
			Status:      "fail",
			Message:     "tmux is not available",
			Remediation: "install tmux 3.0+ and ensure it is on PATH",
			Details:     strings.TrimSpace(string(out)),
		}
	}
	version := strings.TrimSpace(string(out))
	if !versionAtLeast(version, 3, 0) {
		return model.DoctorCheck{
			Name:        "tmux",
			Status:      "fail",
			Message:     "tmux version is too old: " + version,
			Remediation: "upgrade tmux to version 3.0 or newer",
		}
	}
	return model.DoctorCheck{Name: "tmux", Status: "ok", Message: version}
}

func checkClaude() model.DoctorCheck {
	path, err := exec.LookPath("claude")
	if err != nil {
		return model.DoctorCheck{
			Name:        "claude",
			Status:      "fail",
			Message:     "claude CLI is not available",
			Remediation: "install claude and ensure it is on PATH",
		}
	}
	return model.DoctorCheck{Name: "claude", Status: "ok", Message: path}
}

func checkGit(ctx context.Context) model.DoctorCheck {
	cmd := exec.CommandContext(ctx, "git", "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return model.DoctorCheck{
			Name:        "git",
			Status:      "fail",
			Message:     "git is not available",
			Remediation: "install git 2.20+ and ensure it is on PATH",
			Details:     strings.TrimSpace(string(out)),
		}
	}
	version := strings.TrimSpace(string(out))
	if !versionAtLeast(version, 2, 20) {
		return model.DoctorCheck{
			Name:        "git",
			Status:      "fail",
			Message:     "git version is too old: " + version,
			Remediation: "upgrade git to version 2.20 or newer",
		}
	}
	return model.DoctorCheck{Name: "git", Status: "ok", Message: version}
}

func checkSettings() model.DoctorCheck {
	path, err := config.ProjectsPath()
	if err != nil {
		return model.DoctorCheck{Name: "settings", Status: "fail", Message: err.Error(), Remediation: "run auto watch init"}
	}
	if _, err := os.Stat(path); err != nil {
		return model.DoctorCheck{
			Name:        "settings",
			Status:      "fail",
			Message:     "project registry is missing",
			Remediation: "run auto watch init",
		}
	}
	cfg, err := config.LoadGlobalConfig(path)
	if err != nil {
		return model.DoctorCheck{
			Name:        "settings",
			Status:      "fail",
			Message:     "failed to load project registry",
			Remediation: "fix ~/.auto/projects.json or rerun auto watch init",
			Details:     err.Error(),
		}
	}
	// Skippable bad entries (malformed id, missing/stale path, duplicates) must
	// not crash the daemon — it runs for the usable projects and skips the rest.
	// Only an unloadable registry (handled above) is fatal.
	usable, skipped := config.UsableGlobalConfig(cfg)
	if len(skipped) > 0 {
		return model.DoctorCheck{
			Name:        "settings",
			Status:      "warn",
			Message:     fmt.Sprintf("%d of %d registered project(s) skipped; using %d", len(skipped), len(cfg.Projects), len(usable.Projects)),
			Remediation: "fix ~/.auto/projects.json or rerun auto watch init",
			Details:     fmt.Sprintf("%s: %s", skipped[0].Code, skipped[0].Message),
		}
	}
	return model.DoctorCheck{Name: "settings", Status: "ok", Message: path}
}

// checkDaemonUnit locates the watch daemon systemd unit (user scope first, then
// system scope) and verifies its ExecStart points at an existing, executable
// binary that uses the current `auto watch start` form. No unit installed is a
// passing state (the daemon is optional); a dangling or stale ExecStart fails.
func checkDaemonUnit() model.DoctorCheck {
	return checkDaemonUnitAt(daemoninstall.DefaultUnitPaths(), os.ReadFile, os.Stat)
}

func checkDaemonUnitAt(
	unitPaths []string,
	readFile func(string) ([]byte, error),
	stat func(string) (os.FileInfo, error),
) model.DoctorCheck {
	const name = "daemon_unit"
	const remediation = "auto watch daemon install"

	unitPath := ""
	var content []byte
	for _, candidate := range unitPaths {
		data, err := readFile(candidate)
		if err != nil {
			continue
		}
		unitPath = candidate
		content = data
		break
	}
	if unitPath == "" {
		return model.DoctorCheck{Name: name, Status: "ok", Message: "no daemon unit installed"}
	}

	execStart, binPath := parseExecStart(string(content))
	if execStart == "" || binPath == "" {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "daemon unit " + unitPath + " has no ExecStart binary",
			Remediation: remediation,
		}
	}

	// A stale unit installed before task 017 invokes the old `autowatch` binary
	// directly (e.g. .../autowatch start) instead of the unified `auto` binary
	// (.../auto watch start). Treat that as a failure even if the binary exists.
	if filepath.Base(binPath) == "autowatch" {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "daemon unit " + unitPath + " references the old autowatch binary",
			Remediation: remediation,
			Details:     "ExecStart=" + execStart,
		}
	}

	info, err := stat(binPath)
	if err != nil || info.IsDir() {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "daemon unit " + unitPath + " ExecStart binary " + binPath + " is missing",
			Remediation: remediation,
			Details:     "ExecStart=" + execStart,
		}
	}
	if info.Mode().Perm()&0o111 == 0 {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "daemon unit " + unitPath + " ExecStart binary " + binPath + " is not executable",
			Remediation: remediation,
			Details:     "ExecStart=" + execStart,
		}
	}

	return model.DoctorCheck{Name: name, Status: "ok", Message: unitPath}
}

// parseExecStart returns the raw ExecStart value and the resolved binary path
// (the first token) from a systemd unit file. Empty strings indicate no
// ExecStart line or no binary token.
func parseExecStart(content string) (execStart, binPath string) {
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		execStart = strings.TrimSpace(strings.TrimPrefix(line, "ExecStart="))
		fields := strings.Fields(execStart)
		if len(fields) > 0 {
			binPath = filepath.Clean(fields[0])
		}
		return execStart, binPath
	}
	return "", ""
}

func checkHostConfig() model.DoctorCheck {
	const name = "host_config"
	path, err := sharedconfig.HostConfigPath()
	if err != nil {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "cannot resolve host config path",
			Remediation: "run auto watch init",
			Details:     err.Error(),
		}
	}
	cfg, err := sharedconfig.LoadHost(path)
	if err != nil {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "host config is missing",
			Remediation: "run auto watch init",
		}
	}
	if err := sharedconfig.ValidateHostID(cfg.HostID); err != nil {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "hostId format is invalid",
			Remediation: "run auto watch init",
			Details:     cfg.HostID,
		}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: path}
}

func checkProjectConfig(repoRoot string, backends []string) model.DoctorCheck {
	path := config.ProjectConfigPath(repoRoot)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return model.DoctorCheck{Name: "project_config", Status: "ok", Message: "project config not present in current repo"}
	}
	cfg, err := config.LoadProjectConfig(repoRoot)
	if err != nil {
		return model.DoctorCheck{
			Name:        "project_config",
			Status:      "fail",
			Message:     "failed to load project config",
			Remediation: "fix .auto/watch/project.json or rerun auto watch init",
			Details:     err.Error() + decodeErrorLine(path, err),
		}
	}
	if errs := config.ValidateProjectConfig(repoRoot, cfg, backends); len(errs) > 0 {
		return model.DoctorCheck{
			Name:        "project_config",
			Status:      "fail",
			Message:     "project config failed validation",
			Remediation: "fix .auto/watch/project.json",
			Errors:      errs,
		}
	}
	if empty := config.TriggersWithoutTasks(cfg); len(empty) > 0 {
		return model.DoctorCheck{
			Name:        "project_config",
			Status:      "warn",
			Message:     "triggers with no tasks do nothing: " + strings.Join(empty, ", "),
			Remediation: "link a task with auto watch trigger add-task --trigger <trigger-id> --task <task-id>, or remove the trigger with auto watch trigger remove --id <trigger-id>",
		}
	}
	return model.DoctorCheck{Name: "project_config", Status: "ok", Message: path}
}

// decodeErrorLine returns " (line N)" for the place in the JSON file at path
// that err, a decode error, points to. It is empty when err carries no
// position: an unknown field, which its message names, or a read error.
func decodeErrorLine(path string, err error) string {
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		return ""
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var offset int64
	switch {
	case errors.As(err, &syntaxErr):
		offset = syntaxErr.Offset
	case errors.As(err, &typeErr):
		offset = typeErr.Offset
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		data = bytes.TrimRight(data, " \t\r\n")
		offset = int64(len(data))
	default:
		return ""
	}
	// The offset counts the bytes read, so the last of them is the bad one.
	before := data[:max(0, min(offset-1, int64(len(data))))]
	return fmt.Sprintf(" (line %d)", bytes.Count(before, []byte("\n"))+1)
}

func versionAtLeast(version string, wantMajor, wantMinor int) bool {
	re := regexp.MustCompile(`(\d+)\.(\d+)`)
	matches := re.FindStringSubmatch(version)
	if len(matches) != 3 {
		return false
	}
	major, _ := strconv.Atoi(matches[1])
	minor, _ := strconv.Atoi(matches[2])
	if major != wantMajor {
		return major > wantMajor
	}
	return minor >= wantMinor
}
