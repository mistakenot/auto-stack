package secretscan

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// repoRoot is the auto-stack checkout this package lives in.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "scripts", "secret-scan.sh")); err != nil {
		t.Skipf("not inside the auto-stack checkout: %v", err)
	}
	return root
}

func readRepoFile(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// hookRepo is a throwaway repository with the secret-scan pre-commit hook
// installed, plus a linked worktree of it: the hook is driven from the linked
// worktree, where git exports GIT_DIR into hooks and tools have broken before.
type hookRepo struct {
	t        *testing.T
	main, wt string
	env      []string
}

func newHookRepo(t *testing.T) *hookRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	script := filepath.Join(repoRoot(t), "scripts", "secret-scan.sh")
	tmp := t.TempDir()
	h := &hookRepo{t: t, main: filepath.Join(tmp, "main"), wt: filepath.Join(tmp, "wt")}
	// Hermetic git: no user or system config (a global core.hooksPath or
	// commit template would change what is being tested).
	// The test may itself run inside a hook; drop the outer repo's git vars.
	h.env = append(filterEnv(os.Environ(), "GIT_DIR", "GIT_INDEX_FILE", "GIT_WORK_TREE"),
		"GIT_CONFIG_GLOBAL="+filepath.Join(tmp, "gitconfig"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test Author", "GIT_AUTHOR_EMAIL=author@example.invalid",
		"GIT_COMMITTER_NAME=Test Author", "GIT_COMMITTER_EMAIL=author@example.invalid",
	)

	hooks := filepath.Join(tmp, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	// The same call `make secret-scan` makes, plus a record of the
	// environment git gave the hook, so the test can prove GIT_DIR was set.
	hook := "#!/usr/bin/env bash\nset -euo pipefail\n" +
		`printf '%s\n' "${GIT_DIR:-}" > "` + filepath.Join(tmp, "hook-git-dir") + "\"\n" +
		`exec "` + script + `" staged` + "\n"
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	h.git(tmp, "init", "-q", "-b", "main", h.main)
	h.git(h.main, "config", "core.hooksPath", hooks)
	h.write(h.main, "README.md", "throwaway repo\n")
	h.git(h.main, "add", "README.md")
	h.git(h.main, "commit", "-q", "-m", "init")
	h.git(h.main, "worktree", "add", "-q", "-b", "feature", h.wt)
	return h
}

func filterEnv(env []string, drop ...string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, d := range drop {
			if k == d {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

func (h *hookRepo) run(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = h.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (h *hookRepo) git(dir string, args ...string) string {
	h.t.Helper()
	out, err := h.run(dir, args...)
	if err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

func (h *hookRepo) write(dir, rel, content string) {
	h.t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// refused commits in the linked worktree and requires the hook to refuse it
// with the file, line, rule and remediation, leaving HEAD unchanged.
func (h *hookRepo) refused(where, rule string, commitArgs ...string) {
	h.t.Helper()
	head := h.git(h.wt, "rev-parse", "HEAD")
	out, err := h.run(h.wt, append([]string{"commit", "-q", "-m", "test"}, commitArgs...)...)
	if err == nil {
		h.t.Fatalf("commit with %s was accepted:\n%s", rule, out)
	}
	for _, want := range []string{where, "[" + rule + "]", "commit refused", "To fix:", AllowlistPath} {
		if !strings.Contains(out, want) {
			h.t.Errorf("hook output lacks %q:\n%s", want, out)
		}
	}
	if got := h.git(h.wt, "rev-parse", "HEAD"); got != head {
		h.t.Fatalf("HEAD moved after a refused commit")
	}
}

func TestPreCommitHookInLinkedWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the scanner and drives git commits")
	}
	h := newHookRepo(t)
	s := fakeSecrets()

	// Warm the build so the timing below measures the hook, not a cold
	// compile (a cold compile happens once per checkout).
	h.write(h.wt, "notes.md", "nothing secret here\n")
	h.git(h.wt, "add", "notes.md")
	h.git(h.wt, "commit", "-q", "-m", "clean commit passes")
	gitDir, err := os.ReadFile(filepath.Join(filepath.Dir(h.main), "hook-git-dir"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gitDir), filepath.Join("worktrees", "wt")) {
		t.Fatalf("hook did not run with the linked worktree's GIT_DIR (got %q); the test is not exercising the linked-worktree case", gitDir)
	}

	t.Run("github token", func(t *testing.T) {
		h.t = t
		h.write(h.wt, "app/config.go", "package app\n\n"+s["github-token"]+"\n")
		h.git(h.wt, "add", "app/config.go")
		start := time.Now()
		h.refused("app/config.go:3", "github-token")
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("hook took %v on a one-file diff; it must run in seconds", d)
		}
		h.git(h.wt, "reset", "-q", "HEAD", "--", "app/config.go")
	})

	t.Run("credential-bearing URL", func(t *testing.T) {
		h.t = t
		h.write(h.wt, "deploy.sh", "#!/bin/sh\n# push\ngit push "+strings.TrimPrefix(s["credential-url"], "remote: ")+"\n")
		h.git(h.wt, "add", "deploy.sh")
		h.refused("deploy.sh:3", "credential-url")
		h.git(h.wt, "reset", "-q", "HEAD", "--", "deploy.sh")
	})

	t.Run("private key block", func(t *testing.T) {
		h.t = t
		h.write(h.wt, "keys/deploy_key", s["private-key"]+"\n"+fake(31, 64, alnum)+"\n")
		h.git(h.wt, "add", "keys/deploy_key")
		h.refused("keys/deploy_key:1", "private-key")
		h.git(h.wt, "reset", "-q", "HEAD", "--", "keys/deploy_key")
	})

	t.Run("commit -a uses a temporary index", func(t *testing.T) {
		h.t = t
		// notes.md is tracked: `git commit -a` stages it into a temporary
		// index named only by GIT_INDEX_FILE, which the scan must read.
		h.write(h.wt, "notes.md", "nothing secret here\n"+s["bearer-token"]+"\n")
		h.refused("notes.md:2", "bearer-token", "-a")
		h.refused("notes.md:2", "bearer-token", "--", "notes.md")
		h.git(h.wt, "checkout", "-q", "--", "notes.md")
	})

	t.Run("allowlist entry lets one value through", func(t *testing.T) {
		h.t = t
		line := s["github-token"]
		value := line[strings.Index(line, `"`)+1 : len(line)-1]
		h.write(h.wt, "fixture_test.go", "package app\n"+line+"\n")
		h.write(h.wt, AllowlistPath, `{"entries": [{"rule": "github-token", "path": "fixture_test.go", "fingerprint": "`+
			Fingerprint(value)+`", "reason": "invented test value"}]}`)
		h.git(h.wt, "add", "fixture_test.go")
		// The allowlist is read from the index: an unstaged entry does not count.
		h.refused("fixture_test.go:2", "github-token")
		h.git(h.wt, "add", AllowlistPath)
		h.git(h.wt, "commit", "-q", "-m", "allowlisted invented value")
	})

	t.Run("deleting a secret is not refused", func(t *testing.T) {
		h.t = t
		h.git(h.wt, "rm", "-q", "fixture_test.go")
		h.git(h.wt, "commit", "-q", "-m", "remove fixture")
	})
}

func TestScannerFailsClosedOnInvalidAllowlist(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the scanner and drives git commits")
	}
	h := newHookRepo(t)
	h.write(h.wt, AllowlistPath, `{"entries": [{"rule": "github-token", "path": "x.go"}]}`)
	h.git(h.wt, "add", AllowlistPath)
	out, err := h.run(h.wt, "commit", "-q", "-m", "bad allowlist")
	if err == nil {
		t.Fatalf("commit with an invalid allowlist was accepted:\n%s", out)
	}
	if !strings.Contains(out, "reason is required") {
		t.Errorf("output lacks the validation message:\n%s", out)
	}
}

// TestRepoTrackedFilesAreClean scans every tracked file of this checkout:
// anything a rule matches must be fixed or carry a reviewed allowlist entry.
func TestRepoTrackedFilesAreClean(t *testing.T) {
	if testing.Short() {
		t.Skip("scans the whole checkout")
	}
	root := repoRoot(t)
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	cmd := exec.Command(filepath.Join(root, "scripts", "secret-scan.sh"), "tracked")
	cmd.Dir = root
	cmd.Env = filterEnv(os.Environ(), "GIT_DIR", "GIT_INDEX_FILE", "GIT_WORK_TREE")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tracked files are not clean (%v):\n%s", err, out)
	}
}
