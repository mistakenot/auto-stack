package applypatch

import (
	"reflect"
	"testing"
)

func TestScriptCalls(t *testing.T) {
	script := "// tools.fake_comment(1)\n" +
		"const s = \"tools.fake_string(2)\";\n" +
		"text(await tools.exec_command({cmd:\"ls\"}));\n" +
		"/* tools.fake_block(3) */ await tools?.write_stdin({session_id: 1});\n" +
		"await tools[\"update_plan\"]({plan: []});\n" +
		"await tools . apply_patch(`x`);\n" +
		"mytools.not_a_tool(4);\n"
	var got []string
	for _, c := range ScriptCalls(script) {
		got = append(got, c.Tool+"|"+c.Raw)
	}
	want := []string{
		`exec_command|{cmd:"ls"}`,
		`write_stdin|{session_id: 1}`,
		`update_plan|{plan: []}`,
		"apply_patch|`x`",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ScriptCalls() tools =\n  %q\nwant\n  %q", got, want)
	}
}

func TestScriptCallsNested(t *testing.T) {
	script := `await tools.wait_agent({targets: [await tools.spawn_agent({message: "go"})]});`
	calls := ScriptCalls(script)
	if len(calls) != 2 || calls[0].Tool != "wait_agent" || calls[1].Tool != "spawn_agent" {
		t.Fatalf("ScriptCalls() = %+v, want wait_agent then spawn_agent", calls)
	}
	if calls[1].Raw != `{message: "go"}` {
		t.Errorf("nested Raw = %q", calls[1].Raw)
	}
}

func TestScriptPatches(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   [][]Change // Changes per apply_patch call
		text   []string   // optional: expected Text per call
	}{
		{
			// The canonical form the fixture scrubber writes.
			name: "canonical scrubbed script",
			script: "text(await tools.apply_patch(\"*** Begin Patch\\n*** Add File: /work/project/file_6.txt\\n+line\\n*** End Patch\"));\n" +
				"text(await tools.exec_command({cmd:\"cmd-1\"}));\n",
			want: [][]Change{{{Kind: Add, Path: "/work/project/file_6.txt"}}},
			text: []string{"*** Begin Patch\n*** Add File: /work/project/file_6.txt\n+line\n*** End Patch"},
		},
		{
			name: "template literal with real newlines",
			script: "const r = await tools.apply_patch(`*** Begin Patch\n*** Update File: src/a.ts\n@@\n-old\n+new\n*** End Patch`);\n" +
				"text(r);",
			want: [][]Change{{{Kind: Update, Path: "src/a.ts"}}},
		},
		{
			name:   "single quotes with escaped quote",
			script: `await tools.apply_patch('*** Begin Patch\n*** Add File: it\'s.md\n+x\n*** End Patch');`,
			want:   [][]Change{{{Kind: Add, Path: "it's.md"}}},
		},
		{
			name: "concatenated literals across lines",
			script: "await tools.apply_patch(\"*** Begin Patch\\n\" +\n" +
				"  \"*** Delete File: a.txt\\n\" +\n" +
				"  '*** Update File: b.txt\\n*** Move to: c.txt\\n' +\n" +
				"  \"*** End Patch\");",
			want: [][]Change{{
				{Kind: Delete, Path: "a.txt"},
				{Kind: Update, Path: "b.txt", MovePath: "c.txt"},
			}},
		},
		{
			name: "array of lines joined",
			script: "await tools.apply_patch([\n  \"*** Begin Patch\",\n  \"*** Add File: x.md\",\n  \"+hi\",\n" +
				"  \"*** Add File: y.md\",\n  \"+yo\",\n  \"*** End Patch\",\n].join(\"\\n\"));",
			want: [][]Change{{{Kind: Add, Path: "x.md"}, {Kind: Add, Path: "y.md"}}},
		},
		{
			name: "variable assigned a template",
			script: "const patch = `*** Begin Patch\n*** Update File: lib/z.go\n@@\n-a\n+b\n*** End Patch`;\n" +
				"const out = await tools.apply_patch(patch);\ntext(out);",
			want: [][]Change{{{Kind: Update, Path: "lib/z.go"}}},
		},
		{
			name: "variable reassigned uses the last assignment before the call",
			script: "let p = \"*** Begin Patch\\n*** Add File: first.md\\n+1\\n*** End Patch\";\n" +
				"await tools.apply_patch(p);\n" +
				"p = \"*** Begin Patch\\n*** Add File: second.md\\n+2\\n*** End Patch\";\n" +
				"if (p == \"\") {}\n" +
				"await tools.apply_patch(p);\n",
			want: [][]Change{
				{{Kind: Add, Path: "first.md"}},
				{{Kind: Add, Path: "second.md"}},
			},
		},
		{
			name: "variable built by concatenation over lines",
			script: "const p =\n  \"*** Begin Patch\\n\" +\n  \"*** Delete File: q.txt\\n\"\n  + \"*** End Patch\";\n" +
				"await tools.apply_patch(p)",
			want: [][]Change{{{Kind: Delete, Path: "q.txt"}}},
		},
		{
			name:   "template substitution kept verbatim",
			script: "const f = 'a.md';\nawait tools.apply_patch(`*** Begin Patch\n*** Add File: docs/${f}\n+${`x${1}`}\n*** End Patch`);",
			want:   [][]Change{{{Kind: Add, Path: "docs/${f}"}}},
		},
		{
			name:   "unicode escapes decode",
			script: `await tools.apply_patch("*** Begin Patch\n*** Add File: caf\u00e9-\u{1F600}-\x41.md\n+x\n*** End Patch");`,
			want:   [][]Change{{{Kind: Add, Path: "café-😀-A.md"}}},
		},
		{
			name: "several calls in a loop body and with other tools between",
			script: "for (const f of files) { await tools.exec_command({cmd: `cat ${f}`}); }\n" +
				"await tools.apply_patch(\"*** Begin Patch\\n*** Add File: one\\n+1\\n*** End Patch\");\n" +
				"await tools.exec_command({cmd: \"go test ./...\"});\n" +
				"await tools.apply_patch(\"*** Begin Patch\\n*** Delete File: two\\n*** End Patch\");\n",
			want: [][]Change{
				{{Kind: Add, Path: "one"}},
				{{Kind: Delete, Path: "two"}},
			},
		},
		{
			name:   "patch text in a comment or a plain string is not a call",
			script: "// tools.apply_patch(\"*** Begin Patch\\n*** Add File: c.md\\n*** End Patch\")\nconst s = 'tools.apply_patch(\"*** Add File: d.md\")';\n",
			want:   nil,
		},
		{
			name:   "argument that cannot be followed yields empty text",
			script: "const p = await buildPatch();\nawait tools.apply_patch(p);\nawait tools.apply_patch(readFile('x.patch'));",
			want:   [][]Change{nil, nil},
			text:   []string{"", ""},
		},
		{
			name:   "empty patch from the denied-edit fixture",
			script: "text(await tools.apply_patch(\"*** Begin Patch\\n*** End Patch\"));\n",
			want:   [][]Change{nil},
		},
		{
			name:   "unterminated script keeps what was read",
			script: "await tools.apply_patch(\"*** Begin Patch\\n*** Add File: cut.md\\n+x",
			want:   [][]Change{{{Kind: Add, Path: "cut.md"}}},
		},
		{
			// PR #174 review: a commented-out assignment is not the value.
			name: "assignment in a comment is ignored",
			script: "const p = '*** Begin Patch\\n*** Delete File: real.txt\\n*** End Patch';\n" +
				"// p = '';\n/* p = 'x'; */\nawait tools.apply_patch(p);",
			want: [][]Change{{{Kind: Delete, Path: "real.txt"}}},
		},
		{
			// PR #174 review: a substitution is code, so a call inside one runs.
			name:   "call inside a template substitution",
			script: "text(`result: ${await tools.apply_patch('*** Begin Patch\\n*** Delete File: real.txt\\n*** End Patch')}`);",
			want:   [][]Change{{{Kind: Delete, Path: "real.txt"}}},
		},
		{
			name: "calls in nested substitutions keep script offsets",
			script: "text(`a ${`b ${await tools.apply_patch(\"*** Begin Patch\\n*** Add File: deep.md\\n+x\\n*** End Patch\")}`} " +
				"tools.apply_patch(\"*** Add File: text-not-code.md\")`);",
			want: [][]Change{{{Kind: Add, Path: "deep.md"}}},
		},
		{
			name:   "no calls",
			script: "text('hello');",
			want:   nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ScriptPatches(tc.script)
			var changes [][]Change
			var texts []string
			for _, p := range got {
				changes = append(changes, p.Changes)
				texts = append(texts, p.Text)
			}
			if !reflect.DeepEqual(changes, tc.want) {
				t.Errorf("ScriptPatches() changes =\n  %#v\nwant\n  %#v\ntexts: %q", changes, tc.want, texts)
			}
			if tc.text != nil && !reflect.DeepEqual(texts, tc.text) {
				t.Errorf("ScriptPatches() texts = %q, want %q", texts, tc.text)
			}
		})
	}
}

func TestScriptCallsInSubstitutionOffset(t *testing.T) {
	script := "text(`x ${await tools.exec_command({cmd: \"ls\"})}`);"
	calls := ScriptCalls(script)
	want := len("text(`x ${await ")
	if len(calls) != 1 || calls[0].Offset != want || calls[0].Raw != `{cmd: "ls"}` {
		t.Fatalf("ScriptCalls() = %+v, want one exec_command at %d", calls, want)
	}
}

func TestScriptPatchesOffset(t *testing.T) {
	script := "x;\nawait tools.apply_patch(\"*** Begin Patch\\n*** Add File: a\\n+1\\n*** End Patch\");"
	got := ScriptPatches(script)
	if len(got) != 1 || got[0].Offset != len("x;\nawait ") {
		t.Fatalf("Offset = %+v, want %d", got, len("x;\nawait "))
	}
}
