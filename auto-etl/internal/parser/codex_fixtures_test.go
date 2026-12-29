package parser

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestCodexFixturesCarryNoRealData guards the committed Codex fixtures: nothing
// in them may look like a real id, path, address, credential or date.
func TestCodexFixturesCarryNoRealData(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "codex", "*", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no Codex fixtures found under testdata/codex")
	}
	// The one deliberate fake credential, in the hand-written fixture.
	const allowed = "https://x-access-token:fake-token-do-not-use@example.invalid/org/repo.git"
	checks := []struct {
		name string
		re   *regexp.Regexp
		ok   func(match string) bool
	}{
		{"uuid that is not a placeholder", regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`),
			func(m string) bool { return strings.HasPrefix(m, "00000000-0000-4000-8") }},
		{"url outside example.invalid", regexp.MustCompile(`https?://[^"\\ ]+`),
			func(m string) bool { return strings.Contains(m, "example.invalid") }},
		{"home or temp path", regexp.MustCompile(`/home/|/Users/|/tmp/|/var/folders/`), nil},
		{"email address", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+\.[a-z]{2,}`), nil},
		{"credential", regexp.MustCompile(`github_pat_|ghp_[A-Za-z0-9]{10}|sk-[A-Za-z0-9]{10}|Bearer [A-Za-z0-9]|AKIA[0-9A-Z]{12}`), nil},
		{"long opaque run", regexp.MustCompile(`[A-Za-z0-9+/=]{60,}`), nil},
		{"date outside the fixture window", regexp.MustCompile(`20[0-9]{2}-[0-9]{2}-[0-9]{2}T`),
			func(m string) bool { return strings.HasPrefix(m, "2026-01-0") || strings.HasPrefix(m, "2025-12-31") }},
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(raw), allowed, "")
		for _, c := range checks {
			for _, m := range c.re.FindAllString(text, -1) {
				if c.ok != nil && c.ok(m) {
					continue
				}
				t.Errorf("%s: %s: %q", f, c.name, m)
			}
		}
	}
}
