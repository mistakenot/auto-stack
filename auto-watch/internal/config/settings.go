package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	sharedconfig "github.com/mistakenot/auto-shared/config"
	"github.com/mistakenot/auto-watch/internal/model"
)

const settingsFileName = "settings.json"

// Settings is the Host-level (global) watch settings file,
// ~/.auto/watch/settings.json. Every field is optional and the file itself may
// be absent.
type Settings struct {
	// DefaultBackend names the Backend a TaskDef with no `backend` field runs
	// on. Empty means the built-in default (tmux). The Backend is never
	// auto-detected: it is this setting or a TaskDef's own field.
	DefaultBackend string `json:"default_backend,omitempty"`
	// QuarantineAfterFailures is the number of consecutive failed runs after
	// which a TaskDef is quarantined (no Trigger dispatches it until it is
	// unquarantined). Zero or absent means the built-in default of 8.
	QuarantineAfterFailures int `json:"quarantine_after_failures,omitempty"`
}

// SettingsPath returns ~/.auto/watch/settings.json.
func SettingsPath() (string, error) {
	dir, err := WatchDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, settingsFileName), nil
}

// LoadSettings reads the global watch settings. A missing file is the zero
// Settings, not an error. Decoding is lenient: before the project registry
// moved to ~/.auto/projects.json this same path held it, so a Host that has
// not migrated yet may still carry a `projects` field here.
func LoadSettings() (Settings, error) {
	path, err := SettingsPath()
	if err != nil {
		return Settings{}, err
	}
	var settings Settings
	if err := sharedconfig.DecodeJSONFile(path, &settings); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Settings{}, nil
		}
		return Settings{}, err
	}
	settings.DefaultBackend = strings.TrimSpace(settings.DefaultBackend)
	return settings, nil
}

// ValidateSettings validates the global watch settings. backends is the set of
// registered Backend names; a non-empty default_backend not among them is an
// unknown_backend error naming the registered ones.
func ValidateSettings(settings Settings, backends []string) []model.ValidationError {
	errs := []model.ValidationError{}
	if name := strings.TrimSpace(settings.DefaultBackend); name != "" && !slices.Contains(backends, name) {
		registered := append([]string(nil), backends...)
		sort.Strings(registered)
		errs = append(errs, model.ValidationError{
			Code:    "unknown_backend",
			Path:    "$.default_backend",
			Field:   "default_backend",
			Message: "unknown default backend; registered backends: " + strings.Join(registered, ", "),
			Value:   settings.DefaultBackend,
		})
	}
	if settings.QuarantineAfterFailures < 0 {
		errs = append(errs, model.ValidationError{
			Code:    "invalid_quarantine_after_failures",
			Path:    "$.quarantine_after_failures",
			Field:   "quarantine_after_failures",
			Message: "quarantine_after_failures must be 1 or more; remove it to use the default of 8",
			Value:   settings.QuarantineAfterFailures,
		})
	}
	return errs
}
