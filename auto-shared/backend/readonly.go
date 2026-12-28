package backend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ReadOnlySetupExitCode is the exit code of a read-only command whose mounts
// could not be set up. The inner command was not run. (unshare itself failing
// exits 1, or 127 when it is not installed; the inner command does not run then
// either.)
const ReadOnlySetupExitCode = 96

// readOnlyProbeTimeout bounds ProbeReadOnly, which normally takes milliseconds.
const readOnlyProbeTimeout = 10 * time.Second

// ReadOnlySpec describes a command that must see a repo read-only.
type ReadOnlySpec struct {
	// RepoRoot is the absolute path of the Project's primary checkout. All of
	// it is read-only, .git included. A linked worktree is refused when the
	// command starts: its git folder is outside it and would stay writable.
	RepoRoot string
	// Writable lists folders that stay writable, relative to RepoRoot. Each must
	// exist when the command starts and, with symlinks resolved, be inside the
	// repo and outside .git.
	Writable []string
	// RunDir, when set, is available to Command as $RUN_DIR, as it is in a
	// command given to WriteLaunchScript directly.
	RunDir string
	// Command is the inner bash command line. It starts in the caller's working
	// directory, as the caller's uid and gid, with the caller's environment.
	Command string
}

// ReadOnlyCommand wraps spec.Command so that it, and every process it starts,
// sees the repo read-only. The result is a bash command line: use it as
// LaunchSpec.Command, or run it with `bash -c`.
//
// It uses util-linux `unshare`: a private user and mount namespace in which the
// repo is bind-mounted read-only. Nothing outside the namespace changes, and
// the mounts end with the last process in it. Every step is an exec, so the
// inner command keeps the wrapper's pid and stays in the run's session and
// process group: Backend.Stop ends it like any other run. (`systemd-run -p
// ReadOnlyPaths=` does not have that property, which is why it is not used.)
//
// If any step fails the command exits non-zero, with the reason on stderr, and
// spec.Command does not run.
//
// This guards against accidents, not against a determined escape: a command can
// still ask a process outside the namespace (tmux, herdr, systemd) to write.
// Inside, sudo does not work and files of other users show as owned by nobody.
func ReadOnlyCommand(spec *ReadOnlySpec) (string, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return "", errors.New("read-only command is empty")
	}
	if !filepath.IsAbs(spec.RepoRoot) {
		return "", fmt.Errorf("repo root %q must be an absolute path", spec.RepoRoot)
	}
	if err := checkOneLine("repo root", spec.RepoRoot); err != nil {
		return "", err
	}
	root := filepath.Clean(spec.RepoRoot)
	if root == "/" {
		return "", errors.New("repo root must not be the filesystem root")
	}

	inner := spec.Command
	if spec.RunDir != "" {
		inner = "RUN_DIR=" + shellQuote(spec.RunDir) + "\n" + inner
	}
	args := []string{root, inner}
	for _, folder := range spec.Writable {
		clean, err := checkWritable(folder)
		if err != nil {
			return "", err
		}
		args = append(args, clean)
	}
	// The ids are read before unshare changes them.
	return `unshare --user --map-root-user --mount -- bash -c ` + shellQuote(readOnlyScript) +
		` auto-readonly "$(id -u)" "$(id -g)" ` + ShellJoin(args...), nil
}

func checkOneLine(what, path string) error {
	if strings.ContainsAny(path, "\n\r\x00") {
		return fmt.Errorf("%s %q must not contain a line break or NUL", what, path)
	}
	return nil
}

// checkWritable refuses what can be refused without touching the disk; the
// script checks the resolved folder again when the command starts.
func checkWritable(folder string) (string, error) {
	if strings.TrimSpace(folder) == "" {
		return "", errors.New("writable folder is empty: name a folder inside the repo")
	}
	if err := checkOneLine("writable folder", folder); err != nil {
		return "", err
	}
	if filepath.IsAbs(folder) {
		return "", fmt.Errorf("writable folder %q must be relative to the repo root", folder)
	}
	clean := filepath.Clean(folder)
	if clean == "." || !filepath.IsLocal(clean) {
		return "", fmt.Errorf("writable folder %q must be inside the repo, and not the repo itself", folder)
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "", fmt.Errorf("writable folder %q must not be .git or inside it", folder)
	}
	return clean, nil
}

// readOnlyScript runs as root of the new user namespace. Its arguments are the
// caller's uid and gid, the repo root, the inner command and the writable
// folders. Its variables are prefixed because assigning to a name the caller
// exported would change what the inner command sees.
//
// Two steps are easy to get wrong:
//   - A bind mount does not cover mounts already inside the repo, and a mount
//     keeps flags such as nosuid locked, so each one is remounted by name with
//     its own flags.
//   - The working directory was opened before the bind mount and still refers to
//     the writable one below it, so relative writes would work until the script
//     enters it again.
const readOnlyScript = `set -u
_ro_fail() {
  printf 'read-only launcher: %s; the command was not run\n' "$1" >&2
  exit 96
}
_ro_uid=$1 _ro_gid=$2 _ro_repo=$3 _ro_inner=$4
shift 4

_ro_root=$(cd -- "$_ro_repo" && pwd -P) || _ro_fail "cannot enter the repo $_ro_repo"
[ "$_ro_root" != / ] || _ro_fail "the repo $_ro_repo is the filesystem root"
if [ -L "$_ro_root/.git" ] || { [ -e "$_ro_root/.git" ] && [ ! -d "$_ro_root/.git" ]; }; then
  _ro_fail "the git folder of $_ro_repo is outside it and would stay writable: use the primary checkout"
fi

_ro_writable=()
for _ro_arg in "$@"; do
  [ -d "$_ro_root/$_ro_arg" ] || _ro_fail "writable folder $_ro_arg is not an existing folder in $_ro_repo"
  _ro_dir=$(cd -- "$_ro_root/$_ro_arg" && pwd -P) || _ro_fail "cannot enter writable folder $_ro_arg"
  case $_ro_dir in
    "$_ro_root/.git" | "$_ro_root/.git/"*) _ro_fail "writable folder $_ro_arg is in .git" ;;
    "$_ro_root/"?*) _ro_writable+=("$_ro_dir") ;;
    *) _ro_fail "writable folder $_ro_arg is not inside $_ro_repo" ;;
  esac
done

mount --rbind -- "$_ro_root" "$_ro_root" || _ro_fail "cannot bind mount $_ro_repo"
_ro_mounts=() _ro_options=()
while read -r _ _ _ _ _ro_target _ro_flags _; do
  printf -v _ro_target %b "$_ro_target"
  case $_ro_target in
    "$_ro_root" | "$_ro_root/"*) ;;
    *) continue ;;
  esac
  _ro_opts=remount,bind,ro
  for _ro_flag in nosuid nodev noexec noatime nodiratime relatime nosymfollow; do
    case ",$_ro_flags," in *",$_ro_flag,"*) _ro_opts+=,$_ro_flag ;; esac
  done
  _ro_mounts+=("$_ro_target") _ro_options+=("$_ro_opts")
done < /proc/self/mountinfo
[ "${#_ro_mounts[@]}" -gt 0 ] || _ro_fail "the bind mount of $_ro_repo is missing"

for _ro_dir in ${_ro_writable[@]+"${_ro_writable[@]}"}; do
  mount --rbind -- "$_ro_dir" "$_ro_dir" || _ro_fail "cannot bind mount writable folder $_ro_dir"
done
for _ro_i in "${!_ro_mounts[@]}"; do
  for _ro_dir in ${_ro_writable[@]+"${_ro_writable[@]}"}; do
    case ${_ro_mounts[_ro_i]} in "$_ro_dir" | "$_ro_dir/"*) continue 2 ;; esac
  done
  mount -o "${_ro_options[_ro_i]}" -- "${_ro_mounts[_ro_i]}" || _ro_fail "cannot make ${_ro_mounts[_ro_i]} read-only"
done

cd -- "$PWD" || _ro_fail "cannot enter $PWD again"
exec unshare --user --map-user="$_ro_uid" --map-group="$_ro_gid" -- bash -c "$_ro_inner"`

// ShellJoin quotes args into one bash command line that runs exactly them. Use
// it to build a ReadOnlySpec.Command from an argument list.
func ShellJoin(args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// ReadOnlyProbe says whether read-only commands can run on this Host.
type ReadOnlyProbe struct {
	Available bool
	// Reason says why not. Empty when Available.
	Reason string
	// Remediation says what to do about it. Empty when Available.
	Remediation string
}

// ProbeReadOnly runs a command through the real launcher against a temp
// directory: the repo must refuse a write and a writable folder must accept
// one. It must run as the user, and with the PATH, that will run the command.
func ProbeReadOnly(ctx context.Context) ReadOnlyProbe {
	if runtime.GOOS != "linux" {
		return ReadOnlyProbe{
			Reason:      "read-only runs need Linux mount namespaces; this is " + runtime.GOOS,
			Remediation: "remove readonly from the TaskDef, or run it on a Linux Host",
		}
	}
	for _, tool := range []string{"bash", "unshare", "mount", "id"} {
		if _, err := exec.LookPath(tool); err != nil {
			return ReadOnlyProbe{
				Reason:      tool + " is not on PATH",
				Remediation: "install util-linux, bash and coreutils, and make sure PATH includes them",
			}
		}
	}
	if err := tryReadOnly(ctx); err != nil {
		return ReadOnlyProbe{Reason: err.Error(), Remediation: readOnlyRemediation(os.ReadFile)}
	}
	return ReadOnlyProbe{Available: true}
}

func tryReadOnly(ctx context.Context) error {
	repo, err := os.MkdirTemp("", "auto-readonly-probe-")
	if err != nil {
		return fmt.Errorf("create probe directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(repo) }()
	if err := os.Mkdir(filepath.Join(repo, "writable"), 0o700); err != nil {
		return fmt.Errorf("create probe directory: %w", err)
	}
	command, err := ReadOnlyCommand(&ReadOnlySpec{
		RepoRoot: repo,
		Writable: []string{"writable"},
		Command: `if (: > blocked) 2>/dev/null; then echo "the repo is still writable"; exit 1; fi
if ! : > writable/probe; then echo "the writable folder is not writable"; exit 1; fi`,
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, readOnlyProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", command) //nolint:gosec // built above from fixed text
	cmd.Dir = repo
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.Join(strings.Fields(string(out)), " "))
	}
	// Do not trust the exit code alone: look at the result from outside.
	if _, err := os.Stat(filepath.Join(repo, "writable", "probe")); err != nil {
		return fmt.Errorf("the command did not run: %w", err)
	}
	return nil
}

// readOnlyRemediation names the kernel setting that blocks unprivileged
// namespaces, if one of the known ones does.
func readOnlyRemediation(readFile func(string) ([]byte, error)) string {
	for _, setting := range []struct{ name, blocking, allow string }{
		{"kernel.apparmor_restrict_unprivileged_userns", "1", "0"},
		{"kernel.unprivileged_userns_clone", "0", "1"},
		{"user.max_user_namespaces", "0", "10000"},
	} {
		data, err := readFile("/proc/sys/" + strings.ReplaceAll(setting.name, ".", "/"))
		if err == nil && strings.TrimSpace(string(data)) == setting.blocking {
			return fmt.Sprintf("this Host restricts unprivileged user namespaces: run `sudo sysctl -w %s=%s`, and add it to /etc/sysctl.d to keep it", setting.name, setting.allow)
		}
	}
	return "allow this user to create user and mount namespaces (a container needs them allowed by its seccomp and AppArmor profiles)"
}
