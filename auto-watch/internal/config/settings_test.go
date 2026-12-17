package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
