package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	sharedconfig "github.com/mistakenot/auto-shared/config"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/textout"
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
	// GitTimeout is a Go duration string (e.g. "60s") bounding each git
	// command the daemon runs. A git command still running past it is killed
	// and fails its dispatch (or skips its Trigger) for this tick. Empty means
	// the built-in default, DefaultGitTimeout.
	GitTimeout string `json:"git_timeout,omitempty"`
}

// DefaultGitTimeout is the git_timeout used when the setting is absent.
const DefaultGitTimeout = gitx.DefaultTimeout

// GitTimeoutDuration returns the git_timeout setting as a duration, or
// DefaultGitTimeout when it is empty. Call it only on settings that passed
// ValidateSettings; an unparseable value also yields the default.
func (s Settings) GitTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(s.GitTimeout))
	if err != nil || d <= 0 {
		return DefaultGitTimeout
	}
	return d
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
	settings.GitTimeout = strings.TrimSpace(settings.GitTimeout)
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
	if raw := strings.TrimSpace(settings.GitTimeout); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil || d <= 0 {
			errs = append(errs, model.ValidationError{
				Code:    "invalid_git_timeout",
				Path:    "$.git_timeout",
				Field:   "git_timeout",
				Message: "git_timeout must be a positive Go duration such as \"60s\" or \"2m\"; remove it to use the default of " + DefaultGitTimeout.String(),
				Value:   settings.GitTimeout,
			})
		}
	}
	return errs
}

// SettingsError is why the global watch settings stop `auto watch start`. The
// message and the remediation are separate so `auto watch start` (which prints
// both) and `auto watch doctor` (which reports them as a check) say the same
// thing.
type SettingsError struct {
	Message     string
	Remediation string
}

func (e *SettingsError) Error() string {
	return e.Message + "\n" + e.Remediation
}

// ResolveSettings loads the global watch settings and validates them against
// the registered Backend names. It is the one load-and-validate path shared by
// `auto watch start` and `auto watch doctor`, so the two cannot drift: any
// error it returns is a *SettingsError and stops the start.
func ResolveSettings(backends []string) (Settings, error) {
	path, err := SettingsPath()
	if err != nil {
		return Settings{}, &SettingsError{
			Message:     fmt.Sprintf("cannot resolve the global watch settings path: %v", err),
			Remediation: "set HOME to the daemon user's home directory",
		}
	}
	settings, err := LoadSettings()
	if err != nil {
		return Settings{}, &SettingsError{
			Message:     fmt.Sprintf("load global watch settings: %v", err),
			Remediation: "fix or remove " + path,
		}
	}
	if errs := ValidateSettings(settings, backends); len(errs) > 0 {
		registered := append([]string(nil), backends...)
		sort.Strings(registered)
		// One remediation per invalid field, in the order the errors are listed.
		remediations := []string{}
		for i := range errs {
			switch errs[i].Field {
			case "default_backend":
				remediations = append(remediations, fmt.Sprintf("set default_backend in %s to one of: %s, or remove it to use %s",
					path, strings.Join(registered, ", "), model.DefaultBackend))
			case "quarantine_after_failures":
				remediations = append(remediations, fmt.Sprintf("set quarantine_after_failures in %s to 1 or more, or remove it to use the default of 8", path))
			case "git_timeout":
				remediations = append(remediations, fmt.Sprintf("set git_timeout in %s to a positive duration such as \"60s\", or remove it to use the default of %s", path, DefaultGitTimeout))
			}
		}
		return Settings{}, &SettingsError{
			Message:     "global watch settings are invalid:\n" + textout.FormatValidationErrors(errs),
			Remediation: strings.Join(remediations, "\n"),
		}
	}
	return settings, nil
}
