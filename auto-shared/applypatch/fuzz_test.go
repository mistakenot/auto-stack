package applypatch

import (
	"strings"
	"testing"
)

var fuzzSeeds = []string{
	"",
	"*** Begin Patch\n*** Add File: a\n+1\n*** End Patch",
	"*** Begin Patch\n*** Update File: a\n*** Move to: b\n@@\n-x\n+y\n*** End of File\n*** End Patch",
	"apply_patch <<'EOF'\n*** Begin Patch\n*** Delete File: d\n*** End Patch\nEOF",
	"*** Update File: \r\n*** Move to:",
	"text(await tools.apply_patch(\"*** Begin Patch\\n*** Add File: x\\n+line\\n*** End Patch\"));",
	"const p = `*** Begin Patch\n*** Add File: ${f}\n+1\n*** End Patch`; await tools.apply_patch(p);",
	"await tools[\"apply_patch\"]([\"*** Begin Patch\", \"*** Delete File: z\", \"*** End Patch\"].join(\"\\n\"))",
	"tools.apply_patch(`${`${`",
	"tools.apply_patch(\"\\u{110000}\\x\\u12\\",
	"tools?.",
	"tools[",
	"/* unterminated",
	"p = ; tools.apply_patch(p",
}

// FuzzParse checks Parse never panics and every change it returns is well
// formed: a known kind, a non-empty single-line path, and a move only on an
// update.
func FuzzParse(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, patch string) {
		checkChanges(t, Parse(patch))
	})
}

// FuzzScriptPatches checks the script scanner never panics or loops, and
// that what it returns is consistent.
func FuzzScriptPatches(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, script string) {
		for _, c := range ScriptCalls(script) {
			if c.Offset < 0 || c.Offset >= len(script) || !strings.HasPrefix(script[c.Offset:], "tools") {
				t.Fatalf("call offset %d does not point at tools", c.Offset)
			}
		}
		for _, p := range ScriptPatches(script) {
			if p.Offset < 0 || p.Offset >= len(script) {
				t.Fatalf("patch offset %d out of range", p.Offset)
			}
			checkChanges(t, p.Changes)
		}
	})
}

func checkChanges(t *testing.T, changes []Change) {
	t.Helper()
	for _, c := range changes {
		switch c.Kind {
		case Add, Update, Delete:
		default:
			t.Fatalf("unknown kind %q", c.Kind)
		}
		if c.Path == "" || strings.ContainsAny(c.Path, "\n") || c.Path != strings.TrimSpace(c.Path) {
			t.Fatalf("bad path %q", c.Path)
		}
		if c.MovePath != "" && c.Kind != Update {
			t.Fatalf("move on %s", c.Kind)
		}
		if strings.ContainsAny(c.MovePath, "\n") || c.MovePath != strings.TrimSpace(c.MovePath) {
			t.Fatalf("bad move path %q", c.MovePath)
		}
	}
	_ = Paths(changes)
}
