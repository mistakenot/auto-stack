package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
)

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s: %v", link, err)
	}
}

// TestValidateReadonlyAndWritable: one case per rule on the two fields. Each
// error carries its code, path, field and value, and says how to fix it.
func TestValidateReadonlyAndWritable(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	outside := filepath.Join(parent, "outside")
	for _, dir := range []string{filepath.Join(repo, ".git", "refs"), filepath.Join(repo, "docs"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink(t, outside, filepath.Join(repo, "escape"))
	mustSymlink(t, filepath.Join(parent, "gone"), filepath.Join(repo, "dangling-out"))
	mustSymlink(t, "docs", filepath.Join(repo, "docs-link"))
	mustSymlink(t, "not-yet", filepath.Join(repo, "dangling-in"))
	mustSymlink(t, ".", filepath.Join(repo, "root-link"))
	mustSymlink(t, ".git", filepath.Join(repo, "git-link"))
	mustSymlink(t, "loop", filepath.Join(repo, "loop"))
	// The Project path itself may go through a symlink.
	linkedRepo := filepath.Join(parent, "repo-link")
	mustSymlink(t, repo, linkedRepo)

	claude := func(writable ...string) model.TaskDef {
		return model.TaskDef{Type: "claude", Prompt: "/triage", Readonly: true, Writable: writable}
	}
	const entry0 = "$.tasks.triage.writable[0]"
	cases := []struct {
		name string
		root string
		def  model.TaskDef
		// code is empty when the TaskDef is valid.
		code, path, field, hint string
		value                   any
	}{
		{name: "readonly alone", def: claude()},
		{name: "existing folder", def: claude("docs")},
		{name: "folder missing on this Host", def: claude(".beads", "docs/reports/new")},
		{name: "symlink that stays inside", def: claude("docs-link/reports", "dangling-in")},
		{name: "repo reached through a symlink", root: linkedRepo, def: claude("docs")},
		{name: "name that only starts with .git", def: claude(".github")},
		{name: "name that only starts with dots", def: claude("..data")},

		{
			name: "readonly bash", def: model.TaskDef{Type: "bash", Command: "echo", Readonly: true},
			code: "readonly_requires_claude", path: "$.tasks.triage.readonly", field: "readonly", hint: "remove readonly", value: true,
		},
		{
			name: "writable without readonly", def: model.TaskDef{Type: "claude", Prompt: "p", Writable: []string{"docs"}},
			code: "writable_requires_readonly", path: "$.tasks.triage.writable", field: "writable", hint: "set readonly to true",
		},
		{
			name: "writable on bash", def: model.TaskDef{Type: "bash", Command: "echo", Writable: []string{"docs"}},
			code: "writable_requires_readonly", path: "$.tasks.triage.writable", field: "writable", hint: "remove writable",
		},
		{name: "empty", def: claude(""), code: "invalid_writable", path: entry0, hint: "folder", value: ""},
		{name: "absolute", def: claude("/etc"), code: "invalid_writable", path: entry0, hint: "relative", value: "/etc"},
		{name: "leading dot slash", def: claude("./docs"), code: "invalid_writable", path: entry0, hint: `write it as "docs"`, value: "./docs"},
		{name: "trailing slash", def: claude("docs/"), code: "invalid_writable", path: entry0, hint: `write it as "docs"`, value: "docs/"},
		{name: "inner dot dot", def: claude("a/../docs"), code: "invalid_writable", path: entry0, hint: `write it as "docs"`, value: "a/../docs"},
		{name: "surrounding space", def: claude(" docs"), code: "invalid_writable", path: entry0, hint: `write it as "docs"`, value: " docs"},
		{name: "star glob", def: claude("docs/*"), code: "invalid_writable", path: entry0, hint: "glob", value: "docs/*"},
		{name: "question glob", def: claude("doc?"), code: "invalid_writable", path: entry0, hint: "glob", value: "doc?"},
		{name: "bracket glob", def: claude("doc[s]"), code: "invalid_writable", path: entry0, hint: "glob", value: "doc[s]"},
		{name: "brace glob", def: claude("{docs,src}"), code: "invalid_writable", path: entry0, hint: "glob", value: "{docs,src}"},
		{name: "duplicate", def: claude("docs", "docs"), code: "duplicate_writable", path: "$.tasks.triage.writable[1]", hint: "remove", value: "docs"},
		{name: "outside by dot dot", def: claude("../outside"), code: "invalid_writable", path: entry0, hint: "outside the repo", value: "../outside"},
		{name: "outside by symlink", def: claude("escape"), code: "invalid_writable", path: entry0, hint: "outside the repo", value: "escape"},
		{name: "missing folder under an escaping symlink", def: claude("escape/new"), code: "invalid_writable", path: entry0, hint: "outside the repo", value: "escape/new"},
		{name: "dangling symlink to outside", def: claude("dangling-out"), code: "invalid_writable", path: entry0, hint: "outside the repo", value: "dangling-out"},
		{name: "symlink loop", def: claude("loop"), code: "invalid_writable", path: entry0, hint: "resolve", value: "loop"},
		{name: "repo root", def: claude("."), code: "invalid_writable", path: entry0, hint: "repo root", value: "."},
		{name: "symlink to repo root", def: claude("root-link"), code: "invalid_writable", path: entry0, hint: "repo root", value: "root-link"},
		{name: "git dir", def: claude(".git"), code: "invalid_writable", path: entry0, hint: ".git", value: ".git"},
		{name: "under git dir", def: claude(".git/refs"), code: "invalid_writable", path: entry0, hint: ".git", value: ".git/refs"},
		{name: "symlink to git dir", def: claude("git-link/refs"), code: "invalid_writable", path: entry0, hint: ".git", value: "git-link/refs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := tc.root
			if root == "" {
				root = repo
			}
			errs := config.ValidateTaskEntry(root, "triage", tc.def, []string{"tmux"})
			if tc.code == "" {
				if len(errs) != 0 {
					t.Fatalf("want valid, got %#v", errs)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("want exactly one %s error, got %#v", tc.code, errs)
			}
			field := tc.field
			if field == "" {
				field = "writable"
			}
			got := errs[0]
			if got.Code != tc.code || got.Path != tc.path || got.Field != field {
				t.Fatalf("got %#v, want code %s path %s field %s", got, tc.code, tc.path, field)
			}
			if !strings.Contains(got.Message, tc.hint) {
				t.Fatalf("message %q does not contain %q", got.Message, tc.hint)
			}
			if tc.value != nil && got.Value != tc.value {
				t.Fatalf("value = %#v, want %#v", got.Value, tc.value)
			}
			if got.Value == nil {
				t.Fatal("error carries no value")
			}
		})
	}
}

// TestProjectConfigWithoutReadonlyGainsNoFields: loading and saving a config
// that does not use the fields leaves them out, so a daemon that predates them
// can still read it.
func TestProjectConfigWithoutReadonlyGainsNoFields(t *testing.T) {
	repo := t.TempDir()
	if _, _, err := config.EnsureProjectConfig(repo, "demo"); err != nil {
		t.Fatal(err)
	}
	before := `{
  "id": "demo",
  "tasks": {
    "review": {
      "type": "claude",
      "prompt": "/review"
    }
  },
  "triggers": {}
}
`
	path := config.ProjectConfigPath(repo)
	if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProjectConfig(repo, cfg); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != before {
		t.Fatalf("config changed on save:\n%s\nwant:\n%s", after, before)
	}
}
