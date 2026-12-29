package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/config"
)

func writeSettings(t *testing.T, content string) {
	t.Helper()
	path, err := config.SettingsPath()
	if err != nil {
		t.Fatalf("settings path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	path, err := config.SettingsPath()
	if err != nil {
		t.Fatalf("settings path: %v", err)
	}
	if want := filepath.Join(home, ".auto", "watch", "settings.json"); path != want {
		t.Fatalf("settings path = %q, want %q", path, want)
	}

	// No file: zero settings, not an error.
	got, err := config.LoadSettings()
	if err != nil || got.DefaultBackend != "" {
		t.Fatalf("LoadSettings with no file = %+v, %v; want zero, nil", got, err)
	}

	// The value is trimmed; fields this version does not know (including a
	// not-yet-migrated legacy `projects` list) are ignored.
	writeSettings(t, `{"default_backend":"  herdr ","projects":[{"id":"x","path":"/x"}],"later":1}`)
	got, err = config.LoadSettings()
	if err != nil || got.DefaultBackend != "herdr" {
		t.Fatalf("LoadSettings = %+v, %v; want default_backend herdr", got, err)
	}

	writeSettings(t, `{not json`)
	if _, err := config.LoadSettings(); err == nil {
		t.Fatal("malformed settings must be an error, not silently the default")
	}
}

func TestValidateSettings(t *testing.T) {
	backends := []string{"tmux", "herdr"}
	for _, ok := range []string{"", "tmux", "herdr"} {
		if errs := config.ValidateSettings(config.Settings{DefaultBackend: ok}, backends); len(errs) != 0 {
			t.Errorf("default_backend %q should be valid, got %+v", ok, errs)
		}
	}

	errs := config.ValidateSettings(config.Settings{DefaultBackend: "zellij"}, backends)
	if len(errs) != 1 {
		t.Fatalf("want one error, got %+v", errs)
	}
	e := errs[0]
	if e.Code != "unknown_backend" || e.Path != "$.default_backend" || e.Field != "default_backend" || e.Value != "zellij" {
		t.Fatalf("unexpected error shape: %+v", e)
	}
	// The message names every registered Backend, sorted.
	if !strings.Contains(e.Message, "herdr, tmux") {
		t.Fatalf("message should name the registered backends, got %q", e.Message)
	}
}

// git_timeout is a positive Go duration; absent means the default. An invalid
// value is a validation error that ResolveSettings turns into a start blocker
// with a remediation naming the field.
func TestGitTimeoutSetting(t *testing.T) {
	if got := (config.Settings{}).GitTimeoutDuration(); got != config.DefaultGitTimeout {
		t.Fatalf("absent git_timeout = %s, want the default %s", got, config.DefaultGitTimeout)
	}
	if got := (config.Settings{GitTimeout: "90s"}).GitTimeoutDuration(); got != 90*time.Second {
		t.Fatalf("git_timeout 90s = %s", got)
	}
	for _, bad := range []string{"soon", "0s", "-5s", "30"} {
		errs := config.ValidateSettings(config.Settings{GitTimeout: bad}, []string{"tmux"})
		if len(errs) != 1 || errs[0].Code != "invalid_git_timeout" || errs[0].Field != "git_timeout" {
			t.Fatalf("git_timeout %q: want one invalid_git_timeout error, got %+v", bad, errs)
		}
	}
	if errs := config.ValidateSettings(config.Settings{GitTimeout: "2m"}, []string{"tmux"}); len(errs) != 0 {
		t.Fatalf("git_timeout 2m: want no errors, got %+v", errs)
	}

	t.Setenv("HOME", t.TempDir())
	writeSettings(t, `{"git_timeout":" 45s "}`)
	settings, err := config.ResolveSettings([]string{"tmux"})
	if err != nil {
		t.Fatalf("ResolveSettings: %v", err)
	}
	if got := settings.GitTimeoutDuration(); got != 45*time.Second {
		t.Fatalf("resolved git_timeout = %s, want 45s", got)
	}

	writeSettings(t, `{"git_timeout":"forever"}`)
	_, err = config.ResolveSettings([]string{"tmux"})
	var settingsErr *config.SettingsError
	if !errors.As(err, &settingsErr) {
		t.Fatalf("want a *config.SettingsError, got %T: %v", err, err)
	}
	if !strings.Contains(settingsErr.Message, "git_timeout") || !strings.Contains(settingsErr.Remediation, "git_timeout") {
		t.Fatalf("settings error does not name git_timeout: %+v", settingsErr)
	}
}
