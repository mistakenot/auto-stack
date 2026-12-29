package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/daemoninstall"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/shell"
	"github.com/mistakenot/auto-watch/internal/store"
)

// DefaultHookAddr is the hook-ingest address `auto watch start` binds when
// --hook-addr is not given.
const DefaultHookAddr = "127.0.0.1:7787"

// probeTimeout bounds each external call the doctor makes (systemctl, a
// listener dial), so the whole command stays quick.
const probeTimeout = 3 * time.Second

// Options configures Diagnose. Only Backends is required; every other field
// has a default.
type Options struct {
	// CWD is where the current Project is looked up.
	CWD string
	// Backends is the registered Backend names.
	Backends []string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Runner runs systemctl; nil means the real one.
	Runner shell.Runner
	// LookPath finds systemctl; nil means exec.LookPath.
	LookPath func(string) (string, error)
	// UnitPaths are the candidate daemon unit files, user scope first; nil
	// means daemoninstall.DefaultUnitPaths().
	UnitPaths []string
	// HookAddr and RPCAddr are the addresses the daemon would bind. Empty
	// means the value on the installed unit's ExecStart, else the default.
	HookAddr string
	RPCAddr  string
	// DiskFree reports the free bytes on the filesystem holding a path; nil
	// leaves the disk stat unavailable.
	DiskFree func(string) (int64, error)
}

// Report is what `auto watch doctor` prints: the checks, the overall status
// ("fail" when any check failed) and the ops stats.
type Report struct {
	Status string              `json:"status"`
	Checks []model.DoctorCheck `json:"checks"`
	Stats  Stats               `json:"stats"`
}

// Diagnose runs the quick doctor: the prerequisite and config checks of Run,
// then every other condition that stops `auto watch start`, the daemon's
// liveness, and the ops stats. It is read-only, makes no network or git call,
// and bounds each external call. A check that cannot be evaluated is
// "unknown" with the reason, never "fail"; stats never fail the report.
func Diagnose(ctx context.Context, opts *Options) Report {
	o := *opts
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Runner == nil {
		o.Runner = shell.ExecRunner{}
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.UnitPaths == nil {
		o.UnitPaths = daemoninstall.DefaultUnitPaths()
	}
	now := o.Now().UTC()

	_, checks := Run(ctx, o.CWD, o.Backends)

	unit := findUnit(o.UnitPaths, os.ReadFile)
	lockHeld, lockErr := daemonLockHeld()

	db, storeCheck, storeReason := openStoreReadOnly(ctx)
	if db != nil {
		defer func() { _ = db.Close() }()
	}
	checks = append(checks, checkWatchDir(), storeCheck, checkInstanceID(),
		checkHookAddr(ctx, firstNonEmpty(o.HookAddr, unit.flag("--hook-addr"), DefaultHookAddr), lockHeld),
		checkRPCAddr(ctx, firstNonEmpty(o.RPCAddr, unit.flag("--rpc-addr")), lockHeld),
		checkDaemonService(ctx, o.Runner, o.LookPath, unit),
		checkDaemonProcess(lockHeld, lockErr),
		checkHeartbeat(now, lockHeld),
	)
	if check, used := checkReadonly(ctx); used {
		checks = append(checks, check)
	}

	report := Report{Status: "ok", Checks: checks}
	if HasFailures(checks) {
		report.Status = "fail"
	}
	report.Stats = collectStats(ctx, &o, db, storeReason, now)
	return report
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// checkWatchSettings reports the global watch settings (default_backend,
// quarantine_after_failures) with
// the same load-and-validate call, message and remediation as `auto watch
// start`, which exits on the same error.
func checkWatchSettings(backends []string) model.DoctorCheck {
	const name = "watch_settings"
	settings, err := config.ResolveSettings(backends)
	if err != nil {
		check := model.DoctorCheck{Name: name, Status: "fail", Message: err.Error()}
		var settingsErr *config.SettingsError
		if errors.As(err, &settingsErr) {
			check.Message = settingsErr.Message
			check.Remediation = settingsErr.Remediation
		}
		return check
	}
	if settings.DefaultBackend == "" {
		return model.DoctorCheck{Name: name, Status: "ok", Message: "default_backend not set; using " + model.DefaultBackend}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: "default_backend: " + settings.DefaultBackend}
}

// checkWatchDir fails when `auto watch start` could not create or write
// ~/.auto/watch (its first step). A directory that does not exist yet is
// judged by its nearest existing ancestor.
func checkWatchDir() model.DoctorCheck {
	const name = "watch_dir"
	dir, err := config.WatchDir()
	if err != nil {
		return model.DoctorCheck{Name: name, Status: "fail", Message: "cannot resolve the watch dir: " + err.Error(), Remediation: "set HOME to the daemon user's home directory"}
	}
	existing := dir
	for {
		info, statErr := os.Stat(existing)
		if statErr == nil {
			if !info.IsDir() {
				return model.DoctorCheck{Name: name, Status: "fail", Message: existing + " exists but is not a directory", Remediation: "move " + existing + " aside, then run auto watch init"}
			}
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return model.DoctorCheck{Name: name, Status: "unknown", Message: "cannot stat " + dir + ": " + statErr.Error()}
		}
		existing = parent
	}
	const writeAndSearch = 0x2 | 0x1
	if err := syscall.Access(existing, writeAndSearch); err != nil {
		return model.DoctorCheck{Name: name, Status: "fail", Message: existing + " is not writable: " + err.Error(), Remediation: "make " + existing + " writable by the user that runs the daemon"}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: dir}
}

// checkInstanceID fails when `auto watch start` would exit on the store's
// instance id: the sidecar file beside the store exists but cannot be read or
// is malformed. It judges the file with the same store.ReadInstanceID call the
// start uses and creates nothing; a file that does not exist yet is ok (the
// start generates it, and watch_dir covers whether it can be written).
func checkInstanceID() model.DoctorCheck {
	const name = "instance_id"
	path, err := config.DBPath()
	if err != nil {
		return model.DoctorCheck{Name: name, Status: "fail", Message: "cannot resolve the store path: " + err.Error(), Remediation: "set HOME to the daemon user's home directory"}
	}
	file := store.InstanceIDPath(path)
	id, ok, err := store.ReadInstanceID(path)
	if err != nil {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     err.Error(),
			Remediation: "restore " + file + " or make it readable; deleting it makes auto watch start generate a new id, after which sessions started under the old id are left running and untracked",
		}
	}
	if !ok {
		return model.DoctorCheck{Name: name, Status: "ok", Message: "not generated yet; auto watch start creates " + file}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: id + " (" + file + ")"}
}

// openStoreReadOnly opens the store without creating, migrating or writing it,
// and reports whether `auto watch start` could open it. The returned store is
// nil when there is none to read; reason then says why, for the stats.
func openStoreReadOnly(ctx context.Context) (db *store.Store, check model.DoctorCheck, reason string) {
	const name = "store"
	path, err := config.DBPath()
	if err != nil {
		return nil, model.DoctorCheck{Name: name, Status: "fail", Message: "cannot resolve the store path: " + err.Error(), Remediation: "set HOME to the daemon user's home directory"}, err.Error()
	}
	db, err = store.OpenReadOnly(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		reason = "store not created yet"
		return nil, model.DoctorCheck{Name: name, Status: "ok", Message: reason + "; auto watch start creates " + path}, reason
	}
	var version int
	if err == nil {
		version, err = db.SchemaVersion(ctx)
		if err != nil && strings.Contains(err.Error(), "no such table") {
			_ = db.Close()
			reason = "store has no schema yet"
			return nil, model.DoctorCheck{Name: name, Status: "ok", Message: reason + "; auto watch start migrates " + path}, reason
		}
	}
	if err != nil {
		if db != nil {
			_ = db.Close()
		}
		if store.IsBusy(err) {
			reason = "store is locked by another process: " + err.Error()
			return nil, model.DoctorCheck{Name: name, Status: "unknown", Message: reason}, reason
		}
		reason = "cannot read the store: " + err.Error()
		return nil, model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     reason,
			Remediation: "move " + path + " aside (auto watch start creates a new store), or put back a backup copy",
		}, reason
	}
	return db, model.DoctorCheck{Name: name, Status: "ok", Message: fmt.Sprintf("%s (schema v%d)", path, version)}, ""
}

// checkHookAddr fails when the daemon is not running and something already
// answers on the hook-ingest address: `auto watch start` would exit on the
// bind. It dials rather than binds, so the probe can never take the address
// from a daemon that is starting.
func checkHookAddr(ctx context.Context, addr string, daemonRunning bool) model.DoctorCheck {
	const name = "hook_addr"
	if daemonRunning {
		return model.DoctorCheck{Name: name, Status: "ok", Message: addr + " (daemon is running)"}
	}
	if dialable(ctx, "tcp", addr) {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     addr + " is already in use, so auto watch start cannot bind its hook listener",
			Remediation: "stop the process listening on " + addr + ", or start the daemon with --hook-addr <free address>",
		}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: addr + " is free"}
}

// checkRPCAddr is checkHookAddr for the RPC listener. An empty uri means the
// default unix socket in the watch dir. A stale socket is fine (start removes
// it); a live one, or a non-socket file at the path, stops the start.
func checkRPCAddr(ctx context.Context, uri string, daemonRunning bool) model.DoctorCheck {
	const name = "rpc_addr"
	if uri == "" {
		dir, err := config.WatchDir()
		if err != nil {
			return model.DoctorCheck{Name: name, Status: "unknown", Message: "cannot resolve the watch dir: " + err.Error()}
		}
		uri = "unix://" + filepath.Join(dir, "rpc.sock")
	}
	if daemonRunning {
		return model.DoctorCheck{Name: name, Status: "ok", Message: uri + " (daemon is running)"}
	}
	scheme, addr, ok := strings.Cut(uri, "://")
	if !ok || (scheme != "unix" && scheme != "tcp") {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     fmt.Sprintf("RPC address %q is not a unix:// or tcp:// URI, so auto watch start cannot bind it", uri),
			Remediation: "use --rpc-addr unix:///path/to/rpc.sock or tcp://host:port",
		}
	}
	if scheme == "unix" {
		info, err := os.Lstat(addr)
		if errors.Is(err, os.ErrNotExist) {
			return model.DoctorCheck{Name: name, Status: "ok", Message: uri + " is free"}
		}
		if err != nil {
			return model.DoctorCheck{Name: name, Status: "unknown", Message: "cannot stat " + addr + ": " + err.Error()}
		}
		if info.Mode()&os.ModeSocket == 0 {
			return model.DoctorCheck{
				Name:        name,
				Status:      "fail",
				Message:     addr + " exists but is not a socket, so auto watch start cannot bind its RPC listener",
				Remediation: "move " + addr + " aside",
			}
		}
	}
	if dialable(ctx, scheme, addr) {
		return model.DoctorCheck{
			Name:        name,
			Status:      "fail",
			Message:     uri + " is already served by another process, so auto watch start cannot bind its RPC listener",
			Remediation: "stop the process serving " + uri + ", or start the daemon with --rpc-addr <free address>",
		}
	}
	return model.DoctorCheck{Name: name, Status: "ok", Message: uri + " is free"}
}

// dialable reports whether something accepts a connection at addr.
func dialable(ctx context.Context, network, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// daemonLockHeld reports whether a daemon holds the daemon lock, the
// authoritative "a daemon is running" signal. A missing lock file means no
// daemon has ever started; it is not created here.
func daemonLockHeld() (bool, error) {
	path, err := config.LockPath()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return daemon.IsLockHeld(path)
}
