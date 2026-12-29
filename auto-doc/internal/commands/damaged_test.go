package commands

import (
	"testing"

	"github.com/datadyne-io/autodoc/internal/testutil"
)

func TestFindDamagedFiles(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	block := "---\nhash: \"20dd6848\"\nsummary: \"\"\ntitle: \"\"\n---\n"
	ws.WriteFile("src/broken.ts", block+"export const a = 1;\n")
	ws.WriteFile("src/crlf.py", "---\r\nhash: \"20dd6848\"\r\nsummary: \"\"\r\ntitle: \"\"\r\n---\r\nprint(1)\r\n")
	ws.WriteFile("src/empty.go", block)
	// Not damaged: Markdown docs, real YAML documents, a summary that is set.
	ws.WriteFile("docs/ok.md", block+"# Doc\n")
	ws.WriteFile("config/app.yaml", "---\nname: app\n")
	ws.WriteFile("src/other.ts", "---\nhash: \"20dd6848\"\nsummary: \"x\"\ntitle: \"\"\n---\n")
	ws.WriteFile("src/clean.ts", "export const b = 2;\n")

	got, err := findDamagedFiles(ws.Dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"src/broken.ts", "src/crlf.py", "src/empty.go"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i].Path != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
