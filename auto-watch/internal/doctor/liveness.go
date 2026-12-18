package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/shell"
)

// restartWarnThreshold is how many automatic restarts of an active unit are
// worth a warning: the daemon came back, but it has been exiting.
const restartWarnThreshold = 3

// installedUnit is the daemon unit file found on this Host, if any.
type installedUnit struct {
	// Path is the unit file; empty when no unit is installed.
	Path string
	// User is true for a user-scope unit (systemctl --user).
	User bool
	// ExecStart is the unit's ExecStart value.
	ExecStart string
}

// findUnit returns the first unit file that exists among unitPaths. By the
// daemoninstall.DefaultUnitPaths convention every path but the last is user
// scope and the last is system scope.
func findUnit(unitPaths []string, readFile func(string) ([]byte, error)) installedUnit {
	for i, candidate := range unitPaths {
		data, err := readFile(candidate)
		if err != nil {
			continue
		}
		execStart, _ := parseExecStart(string(data))
		return installedUnit{Path: candidate, User: i < len(unitPaths)-1, ExecStart: execStart}
	}
	return installedUnit{}
}

// flag returns the value of a `--name value` or `--name=value` flag on the
// unit's ExecStart, or "" when it is not there.
func (u installedUnit) flag(name string) string {
	fields := strings.Fields(u.ExecStart)
	for i, field := range fields {
		if value, ok := strings.CutPrefix(field, name+"="); ok {
			return value
		}
		if field == name && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

func (u installedUnit) serviceName() string {
	return filepath.Base(u.Path)
}

// systemctl and journalctl render the scope-aware command prefixes used in
// remediation text.
func (u installedUnit) systemctl() string {
	if u.User {
		return "systemctl --user"
	}
	return "sudo systemctl"
}

func (u installedUnit) journalctl() string {
	if u.User {
		return "journalctl --user-unit " + u.serviceName() + " -n 50"
	}
	return "journalctl -u " + u.serviceName() + " -n 50"
}

// checkDaemonService reads the daemon unit's state from systemd so a restart
// loop is visible: an invalid setting makes `auto watch start` exit, and under
// Restart=always nothing else reports it. No unit installed is a passing
// state; no systemctl, or one that cannot answer, is "unknown".
func checkDaemonService(ctx context.Context, runner shell.Runner, lookPath func(string) (string, error), unit installedUnit) model.DoctorCheck {
	const name = "daemon_service"
	if unit.Path == "" {
		return model.DoctorCheck{Name: name, Status: "ok", Message: "no daemon unit installed; systemd does not manage the daemon"}
	}
	if _, err := lookPath("systemctl"); err != nil {
		return model.DoctorCheck{Name: name, Status: "unknown", Message: "systemctl is not on PATH, so the state of " + unit.serviceName() + " cannot be read"}
	}
	args := []string{"show", unit.serviceName(), "--property=ActiveState,SubState,Result,NRestarts,ExecMainStatus"}
	if unit.User {
		args = append([]string{"--user"}, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	stdout, stderr, err := runner.Run(ctx, "systemctl", args...)
	props := map[string]string{}
	for line := range strings.SplitSeq(stdout, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[key] = value
		}
	}
	active := props["ActiveState"]
	if active == "" {
		reason := strings.TrimSpace(stderr)
		if reason == "" && err != nil {
			reason = err.Error()
		}
		if reason == "" {
			reason = "no ActiveState in its output"
		}
		return model.DoctorCheck{Name: name, Status: "unknown", Message: "systemctl could not report the state of " + unit.serviceName() + ": " + reason}
	}

	restarts, restartsErr := strconv.Atoi(props["NRestarts"])
	restartsText := "unknown"
	if restartsErr == nil {
		restartsText = strconv.Itoa(restarts)
	}
	exitStatus := props["ExecMainStatus"]
	if exitStatus == "" {
		exitStatus = "unknown"
	}
	state := fmt.Sprintf("%s is %s (%s); restarts: %s; last exit status: %s", unit.serviceName(), active, props["SubState"], restartsText, exitStatus)
	if result := props["Result"]; result != "" && result != "success" {
		state += "; result: " + result
	}
	readJournal := "read why it exits with: " + unit.journalctl() + "; fix any failing check in this report, then: " + unit.systemctl() + " restart " + unit.serviceName()

	switch {
	case props["SubState"] == "auto-restart", active == "activating" && restarts > 0:
		return model.DoctorCheck{Name: name, Status: "fail", Message: "daemon unit is restarting repeatedly: " + state, Remediation: readJournal}
	case active == "failed":
		return model.DoctorCheck{Name: name, Status: "fail", Message: "daemon unit has failed: " + state, Remediation: readJournal}
	case active == "active" && restarts >= restartWarnThreshold:
		return model.DoctorCheck{
			Name:        name,
			Status:      "warn",
			Message:     state,
			Remediation: "the daemon is up but systemd has restarted it " + restartsText + " times; read why it exited with: " + unit.journalctl(),
		}
	case active == "inactive":
		return model.DoctorCheck{Name: name, Status: "warn", Message: state, Remediation: unit.systemctl() + " start " + unit.serviceName()}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: state}
}

// checkDaemonProcess compares the pid file with the live process. The daemon
// lock is the authority on whether a daemon runs; the pid file says which
// process it should be. A daemon that is simply not running is a warning, not
// a failure: the checks above say whether it could start.
func checkDaemonProcess(lockHeld bool, lockErr error) model.DoctorCheck {
	const name = "daemon_process"
	if lockErr != nil {
		return model.DoctorCheck{Name: name, Status: "unknown", Message: "cannot probe the daemon lock: " + lockErr.Error()}
	}
	pid, pidErr := readPIDFile()
	alive := pidErr == nil && processAlive(pid)
	notRunning := "auto watch daemon install (run under systemd), or auto watch start (foreground)"
	switch {
	case lockHeld && alive:
		return model.DoctorCheck{Name: name, Status: "ok", Message: fmt.Sprintf("daemon is running (pid %d)", pid)}
	case lockHeld && pidErr != nil:
		return model.DoctorCheck{Name: name, Status: "warn", Message: "a daemon holds the daemon lock but the pid file is missing or unreadable: " + pidErr.Error(), Remediation: "auto watch daemon restart"}
	case lockHeld:
		return model.DoctorCheck{Name: name, Status: "warn", Message: fmt.Sprintf("a daemon holds the daemon lock but the pid file names pid %d, which is not alive", pid), Remediation: "auto watch daemon restart"}
	case errors.Is(pidErr, os.ErrNotExist):
		return model.DoctorCheck{Name: name, Status: "warn", Message: "daemon is not running (no pid file)", Remediation: notRunning}
	case pidErr != nil:
		return model.DoctorCheck{Name: name, Status: "warn", Message: "daemon is not running; the pid file is unreadable: " + pidErr.Error(), Remediation: notRunning}
	case alive:
		return model.DoctorCheck{Name: name, Status: "warn", Message: fmt.Sprintf("daemon is not running; the pid file names pid %d, which is alive but does not hold the daemon lock", pid), Remediation: notRunning}
	}
	return model.DoctorCheck{Name: name, Status: "warn", Message: fmt.Sprintf("daemon is not running; the pid file names pid %d, which is dead", pid), Remediation: notRunning}
}

func readPIDFile() (int, error) {
	path, err := config.PIDPath()
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	var payload struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	if payload.PID <= 0 {
		return 0, fmt.Errorf("%s carries no pid", path)
	}
	return payload.PID, nil
}

// processAlive reports whether a process with this pid exists. EPERM means it
// exists but belongs to another user.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// checkHeartbeat applies the stale_heartbeat rule of `auto watch health`
// (daemon.EvaluateHeartbeat). A running daemon that is not ticking is a
// failure: systemd still calls it active. A stale heartbeat with no daemon
// running only repeats what daemon_process says, so it is a warning.
func checkHeartbeat(now time.Time, daemonRunning bool) model.DoctorCheck {
	const name = "heartbeat"
	path, err := config.HeartbeatPath()
	if err != nil {
		return model.DoctorCheck{Name: name, Status: "unknown", Message: "cannot resolve the heartbeat path: " + err.Error()}
	}
	state := daemon.EvaluateHeartbeat(path, now)
	switch {
	case state.Stale && daemonRunning:
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     "daemon is running but not ticking: " + state.Message,
			Remediation: "auto watch daemon restart (or restart the foreground auto watch start), then run auto watch health",
		}
	case state.Stale:
		return model.DoctorCheck{Name: name, Status: "warn", Message: state.Message + " (daemon is not running)"}
	case state.Heartbeat != nil && state.Heartbeat.LastError != "":
		return model.DoctorCheck{Name: name, Status: "warn", Message: state.Message, Remediation: "the last tick failed; run auto watch logs --level error"}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: state.Message}
}
