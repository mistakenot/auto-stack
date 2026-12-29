package backend

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// These tests need no namespace support, so they run everywhere. The behaviour
// of the kernel, tmux and systemd is in readonly_e2e_test.go.

func TestReadOnlyCommandRejectsBadSpec(t *testing.T) {
	valid := ReadOnlySpec{RepoRoot: "/repo", Command: "true"}
	cases := map[string]struct {
		mutate func(*ReadOnlySpec)
		want   string
	}{
		"empty command":     {func(s *ReadOnlySpec) { s.Command = "  " }, "command is empty"},
		"empty repo":        {func(s *ReadOnlySpec) { s.RepoRoot = "" }, "absolute path"},
		"relative repo":     {func(s *ReadOnlySpec) { s.RepoRoot = "repo" }, "absolute path"},
		"filesystem root":   {func(s *ReadOnlySpec) { s.RepoRoot = "/x/.." }, "filesystem root"},
		"newline in repo":   {func(s *ReadOnlySpec) { s.RepoRoot = "/re\npo" }, "line break"},
		"empty writable":    {func(s *ReadOnlySpec) { s.Writable = []string{""} }, "writable folder"},
		"absolute writable": {func(s *ReadOnlySpec) { s.Writable = []string{"/tmp"} }, "relative to the repo"},
		"writable root":     {func(s *ReadOnlySpec) { s.Writable = []string{"docs/.."} }, "inside the repo"},
		"writable parent":   {func(s *ReadOnlySpec) { s.Writable = []string{"../other"} }, "inside the repo"},
		"writable .git":     {func(s *ReadOnlySpec) { s.Writable = []string{"./.git/hooks"} }, ".git"},
		"newline writable":  {func(s *ReadOnlySpec) { s.Writable = []string{"a\nb"} }, "line break"},
	}
	if _, err := ReadOnlyCommand(&valid); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spec := valid
			tc.mutate(&spec)
			got, err := ReadOnlyCommand(&spec)
			if err == nil {
				t.Fatalf("accepted, command = %s", got)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestShellJoinRoundTrips(t *testing.T) {
	want := []string{"plain", "two words", "it's", `"$HOME" $(id) \ *`, "", "line\nbreak"}
	out, err := exec.Command("bash", "-c", ShellJoin(append([]string{"printf", `%s\0`}, want...)...)).Output() //nolint:gosec // fixed test input
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("round trip = %q, want %q", got, want)
	}
}

func TestProbeReadOnlyWithoutUnshare(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the probe stops at the operating system here")
	}
	t.Setenv("PATH", pathWithout(t, "unshare"))
	got := ProbeReadOnly(t.Context())
	if got.Available {
		t.Fatal("probe says available with no unshare on PATH")
	}
	if !strings.Contains(got.Reason, "unshare") || !strings.Contains(got.Remediation, "util-linux") {
		t.Fatalf("probe = %+v, want the missing tool and the package that provides it", got)
	}
}

// Runs the real probe wherever the tests run. On a Host that restricts
// namespaces (Ubuntu 24.04, so GitHub's runners) this checks that the reason and
// the fix are the right ones.
func TestProbeReadOnlyExplainsThisHost(t *testing.T) {
	got := ProbeReadOnly(t.Context())
	t.Logf("%+v", got)
	if got.Available {
		if got.Reason != "" || got.Remediation != "" {
			t.Errorf("available, but with a reason: %+v", got)
		}
		return
	}
	if got.Reason == "" || got.Remediation == "" {
		t.Errorf("unavailable without a reason and a remediation: %+v", got)
	}
	const setting = "kernel.apparmor_restrict_unprivileged_userns"
	data, _ := os.ReadFile("/proc/sys/" + strings.ReplaceAll(setting, ".", "/"))
	if strings.TrimSpace(string(data)) == "1" && !strings.Contains(got.Remediation, setting) {
		t.Errorf("remediation %q does not name %s, which is 1 here", got.Remediation, setting)
	}
}

// pathWithout returns a PATH holding every tool the launcher and the launch
// script use except the named one.
func pathWithout(t *testing.T, missing string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"bash", "sh", "cat", "tee", "mv", "id", "touch", "mount", "unshare"} {
		if tool == missing {
			continue
		}
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s is needed by this test: %v", tool, err)
		}
		if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestReadOnlyRemediationNamesTheSetting(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"apparmor": {map[string]string{"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "1\n"}, "kernel.apparmor_restrict_unprivileged_userns=0"},
		"debian":   {map[string]string{"/proc/sys/kernel/unprivileged_userns_clone": "0\n"}, "kernel.unprivileged_userns_clone=1"},
		"limit":    {map[string]string{"/proc/sys/user/max_user_namespaces": "0\n"}, "user.max_user_namespaces="},
		"unknown":  {map[string]string{"/proc/sys/kernel/apparmor_restrict_unprivileged_userns": "0\n"}, "container"},
	} {
		t.Run(name, func(t *testing.T) {
			got := readOnlyRemediation(func(path string) ([]byte, error) {
				if text, ok := tc.files[path]; ok {
					return []byte(text), nil
				}
				return nil, os.ErrNotExist
			})
			if !strings.Contains(got, tc.want) {
				t.Fatalf("remediation %q does not mention %q", got, tc.want)
			}
		})
	}
}
