package codex

import (
	"testing"

	"github.com/mistakenot/auto-shared/applypatch"
)

// The scrubbed code-mode fixture: the script applies a patch, then runs a
// command. Its text is canonical (rebuilt by the scrubber).
func TestScriptToolCallsFixture(t *testing.T) {
	recs, _ := readFixture(t, "paginated-code-mode", "")
	var script *ResponseItem
	for _, r := range recs {
		if r.Kind == KindResponseItem && r.ResponseItem.Name == ToolCodeMode {
			script = r.ResponseItem
		}
	}
	if script == nil {
		t.Fatal("no code-mode exec call")
	}
	calls := ScriptToolCalls(script.Input)
	if len(calls) != 2 || calls[0].Tool != ToolApplyPatch || calls[1].Tool != ToolExecCommand {
		t.Fatalf("calls = %+v", calls)
	}
	if p := calls[0].Patch; p == nil || len(p.Changes) != 1 || p.Changes[0] != (applypatch.Change{Kind: applypatch.Add, Path: "/work/project/file_6.txt"}) {
		t.Fatalf("patch = %+v", calls[0].Patch)
	}
	if !calls[1].CmdResolved || calls[1].Cmd != "cmd-1" {
		t.Fatalf("cmd = %q resolved %v", calls[1].Cmd, calls[1].CmdResolved)
	}
	if ch := script.PatchChanges(); len(ch) != 1 || ch[0].Path != "/work/project/file_6.txt" {
		t.Fatalf("PatchChanges = %+v", ch)
	}
}

// Hand-written scripts in the shapes models actually write, not the
// scrubber's canonical form.
func TestScriptToolCallsHandwritten(t *testing.T) {
	tests := []struct {
		name, script string
		cmd          string
		resolved     bool
		workdir      string
	}{
		{"bare key", `await tools.exec_command({cmd: "git status"})`, "git status", true, ""},
		{"quoted key, single quotes", `await tools.exec_command({"cmd": 'ls -la', "workdir": "/w"})`, "ls -la", true, "/w"},
		{"template", "await tools.exec_command({ cmd: `go test ./... -run 'X'`, yield_time_ms: 1000 })", "go test ./... -run 'X'", true, ""},
		{"template substitution kept", "await tools.exec_command({cmd: `cat ${file}`})", "cat ${file}", true, ""},
		{"escapes", `await tools.exec_command({cmd: "printf \"a\tb\n\" \u0026\u0026 echo \x41"})`, "printf \"a\tb\n\" && echo A", true, ""},
		{"concatenation over lines", "await tools.exec_command({cmd: \"git diff \" +\n  \"--stat\", workdir: \"/w\"})", "git diff --stat", true, "/w"},
		{"array", `await tools.exec_command({cmd: ["bash", "-lc", "make test"]})`, "bash -lc make test", true, ""},
		{"variable", "const c = \"rg -n foo\";\nawait tools.exec_command({cmd: c});", "rg -n foo", true, ""},
		{"shorthand", "let cmd = 'sed -n 1,20p a.go'\nconst workdir = \"/w\"\nawait tools.exec_command({cmd, workdir})", "sed -n 1,20p a.go", true, "/w"},
		{"reassigned: last wins", "let cmd = \"one\";\ncmd = \"two\";\nawait tools.exec_command({cmd})", "two", true, ""},
		{"optional chaining", `await tools?.exec_command({cmd:"pwd"})`, "pwd", true, ""},
		{"destructured from data", "for (const [name, cmd] of list) { await tools.exec_command({cmd}) }", "", false, ""},
		{"computed", `await tools.exec_command({cmd: build("x")})`, "", false, ""},
		{"no cmd", `await tools.exec_command({})`, "", false, ""},
		{"not an object", `await tools.exec_command(args)`, "", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := ScriptToolCalls(tt.script)
			if len(calls) != 1 || calls[0].Tool != ToolExecCommand {
				t.Fatalf("calls = %+v", calls)
			}
			c := calls[0]
			if c.Cmd != tt.cmd || c.CmdResolved != tt.resolved || c.Workdir != tt.workdir {
				t.Errorf("cmd %q (resolved %v, workdir %q), want %q (%v, %q)", c.Cmd, c.CmdResolved, c.Workdir, tt.cmd, tt.resolved, tt.workdir)
			}
		})
	}
}

// Several calls, a patch held in a variable, and tool calls inside strings
// and comments that must not count.
func TestScriptToolCallsMixed(t *testing.T) {
	script := "// tools.exec_command({cmd: \"not me\"})\n" +
		"const patch = [\n" +
		"  \"*** Begin Patch\",\n" +
		"  \"*** Update File: a.go\",\n" +
		"  \"*** Move to: b.go\",\n" +
		"  \"@@\",\n" +
		"  \"-x\",\n" +
		"  \"+y\",\n" +
		"  \"*** End Patch\",\n" +
		"];\n" +
		"text(await tools.apply_patch(patch));\n" +
		"const note = \"tools.exec_command({cmd: 'nor me'})\";\n" +
		"text(await tools.exec_command({cmd: \"go build ./...\"}));\n" +
		"text(await tools.write_stdin({session_id: 1, chars: \"y\"}));\n"
	calls := ScriptToolCalls(script)
	if len(calls) != 3 {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[0].Tool != ToolApplyPatch || calls[0].Patch == nil ||
		len(calls[0].Patch.Changes) != 1 || calls[0].Patch.Changes[0] != (applypatch.Change{Kind: applypatch.Update, Path: "a.go", MovePath: "b.go"}) {
		t.Errorf("patch call = %+v", calls[0])
	}
	if calls[1].Cmd != "go build ./..." || calls[2].Tool != "write_stdin" || calls[2].CmdResolved {
		t.Errorf("calls = %+v", calls[1:])
	}
}

func FuzzScriptToolCalls(f *testing.F) {
	f.Add("await tools.exec_command({cmd: `a ${b}` + 'c', workdir})")
	f.Add("let cmd = [\"a\",\n'b'];tools.exec_command({cmd})")
	f.Add(`tools.exec_command({"cmd":"\u00"})`)
	f.Fuzz(func(t *testing.T, script string) {
		_ = ScriptToolCalls(script)
	})
}
