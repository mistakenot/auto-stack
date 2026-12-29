package applypatch

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name  string
		patch string
		want  []Change
	}{
		{
			name:  "add file",
			patch: "*** Begin Patch\n*** Add File: hello.txt\n+hi\n+there\n*** End Patch",
			want:  []Change{{Kind: Add, Path: "hello.txt"}},
		},
		{
			name:  "delete file",
			patch: "*** Begin Patch\n*** Delete File: old.txt\n*** End Patch\n",
			want:  []Change{{Kind: Delete, Path: "old.txt"}},
		},
		{
			name:  "update file with hunks and end of file",
			patch: "*** Begin Patch\n*** Update File: src/app.py\n@@ def f():\n-    pass\n+    return 1\n@@\n ctx\n-a\n+b\n*** End of File\n*** End Patch",
			want:  []Change{{Kind: Update, Path: "src/app.py"}},
		},
		{
			name:  "update with move",
			patch: "*** Begin Patch\n*** Update File: a/old.go\n*** Move to: b/new.go\n@@\n-x\n+y\n*** End Patch",
			want:  []Change{{Kind: Update, Path: "a/old.go", MovePath: "b/new.go"}},
		},
		{
			name:  "pure rename has no hunk",
			patch: "*** Begin Patch\n*** Update File: a.txt\n*** Move to: b.txt\n*** End Patch",
			want:  []Change{{Kind: Update, Path: "a.txt", MovePath: "b.txt"}},
		},
		{
			name: "several files in order",
			patch: "*** Begin Patch\n*** Environment ID: env\n" +
				"*** Add File: new.md\n+# title\n" +
				"*** Update File: main.go\n@@\n-a\n+b\n" +
				"*** Delete File: gone.txt\n" +
				"*** Update File: x.go\n*** Move to: y.go\n@@\n c\n" +
				"*** End Patch",
			want: []Change{
				{Kind: Add, Path: "new.md"},
				{Kind: Update, Path: "main.go"},
				{Kind: Delete, Path: "gone.txt"},
				{Kind: Update, Path: "x.go", MovePath: "y.go"},
			},
		},
		{
			name:  "absolute paths returned as given",
			patch: "*** Begin Patch\n*** Add File: /home/u/repo/docs/a.md\n+x\n*** End Patch",
			want:  []Change{{Kind: Add, Path: "/home/u/repo/docs/a.md"}},
		},
		{
			name:  "paths with spaces kept, surrounding whitespace dropped",
			patch: "*** Begin Patch\n*** Add File: my notes/a b.md  \n+x\n*** End Patch",
			want:  []Change{{Kind: Add, Path: "my notes/a b.md"}},
		},
		{
			name:  "heredoc wrapped",
			patch: "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: f.txt\n@@\n-a\n+b\n*** End Patch\nEOF\n",
			want:  []Change{{Kind: Update, Path: "f.txt"}},
		},
		{
			name:  "bare heredoc wrapped",
			patch: "<<\"EOF\"\n*** Begin Patch\n*** Delete File: f.txt\n*** End Patch\nEOF",
			want:  []Change{{Kind: Delete, Path: "f.txt"}},
		},
		{
			name:  "surrounding whitespace and CRLF",
			patch: "\n\n  *** Begin Patch\r\n*** Add File: w.txt\r\n+x\r\n  *** Delete File: d.txt  \r\n*** End Patch\r\n\n",
			want:  []Change{{Kind: Add, Path: "w.txt"}, {Kind: Delete, Path: "d.txt"}},
		},
		{
			name:  "missing begin and end markers",
			patch: "*** Update File: only.go\n@@\n-a\n+b",
			want:  []Change{{Kind: Update, Path: "only.go"}},
		},
		{
			name:  "two patches in one text",
			patch: "*** Begin Patch\n*** Add File: a\n+1\n*** End Patch\n*** Begin Patch\n*** Add File: b\n+2\n*** End Patch",
			want:  []Change{{Kind: Add, Path: "a"}, {Kind: Add, Path: "b"}},
		},
		{
			name: "header-like content is not a change",
			// An added line and a context line that look like headers are file
			// content, not headers.
			patch: "*** Begin Patch\n*** Add File: doc.md\n+*** Delete File: nope.txt\n" +
				"*** Update File: patch.md\n@@\n *** Add File: nope2.txt\n-*** Update File: nope3.txt\n+x\n*** End Patch",
			want: []Change{{Kind: Add, Path: "doc.md"}, {Kind: Update, Path: "patch.md"}},
		},
		{
			name:  "empty line inside an update hunk is context",
			patch: "*** Begin Patch\n*** Update File: a.go\n@@\n a\n\n b\n+c\n*** End Patch",
			want:  []Change{{Kind: Update, Path: "a.go"}},
		},
		{
			name:  "empty patch",
			patch: "*** Begin Patch\n*** End Patch",
			want:  nil,
		},
		{
			name:  "empty input",
			patch: "",
			want:  nil,
		},
		{
			name:  "header with no path is skipped",
			patch: "*** Begin Patch\n*** Add File: \n+x\n*** Delete File: keep.txt\n*** End Patch",
			want:  []Change{{Kind: Delete, Path: "keep.txt"}},
		},
		{
			name:  "move to without an update is ignored",
			patch: "*** Begin Patch\n*** Move to: x\n*** Add File: y\n+1\n*** End Patch",
			want:  []Change{{Kind: Add, Path: "y"}},
		},
		{
			name:  "move to not directly after the update header is ignored",
			patch: "*** Begin Patch\n*** Update File: a\n@@\n-1\n+2\n*** Move to: b\n*** End Patch",
			want:  []Change{{Kind: Update, Path: "a"}},
		},
		{
			name:  "truncated mid-hunk keeps what was read",
			patch: "*** Begin Patch\n*** Add File: a\n+1\n*** Update File: b\n@@\n-x",
			want:  []Change{{Kind: Add, Path: "a"}, {Kind: Update, Path: "b"}},
		},
		{
			name:  "prose around a patch",
			patch: "Here is the patch:\n*** Begin Patch\n*** Delete File: z\n*** End Patch\nDone.",
			want:  []Change{{Kind: Delete, Path: "z"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Parse(tc.patch)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Parse() =\n  %#v\nwant\n  %#v", got, tc.want)
			}
		})
	}
}

func TestPaths(t *testing.T) {
	changes := []Change{
		{Kind: Update, Path: "a", MovePath: "b"},
		{Kind: Add, Path: "c"},
		{Kind: Update, Path: "a"},
		{Kind: Delete, Path: "b"},
	}
	got := Paths(changes)
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Paths() = %v, want %v", got, want)
	}
	if got := Paths(nil); got != nil {
		t.Errorf("Paths(nil) = %v, want nil", got)
	}
}
