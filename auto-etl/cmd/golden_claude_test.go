package cmd

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The golden output was produced by the Claude-only pipeline BEFORE the agent
// seam existed (auto-cb5.2, golden committed in fa79f51). Carrying the agent
// through the pipeline and adding Codex discovery must not change a single byte
// of what a Claude-only input produces — even with a Codex tree discovered
// beside it. Regenerate only for an intended output change:
//
//	UPDATE_GOLDEN=1 go test ./cmd -run TestClaudeOnlyOutputIsByteIdentical
func TestClaudeOnlyOutputIsByteIdentical(t *testing.T) {
	goldenDir, err := filepath.Abs(filepath.Join("testdata", "golden-claude"))
	if err != nil {
		t.Fatal(err)
	}
	fixtures, err := filepath.Abs(filepath.Join("..", "internal", "parser", "testdata"))
	if err != nil {
		t.Fatal(err)
	}

	// Work from a temp dir with relative paths: source_path is stored in the
	// rows, so the input must sit at the same path on every machine.
	work := t.TempDir()
	t.Chdir(work)
	copyClaudeFixtures(t, fixtures, "claude")

	runGoldenSessionETL(t, "claude", "out", filepath.Join(fixtures, "codex"))

	got := parquetTree(t, "out")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.RemoveAll(goldenDir); err != nil {
			t.Fatal(err)
		}
		for rel, data := range got {
			dst := filepath.Join(goldenDir, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("golden updated: %d files", len(got))
		return
	}

	want := parquetTree(t, goldenDir)
	if len(want) == 0 {
		t.Fatal("golden tree is empty; regenerate it with UPDATE_GOLDEN=1")
	}
	for rel, w := range want {
		g, ok := got[rel]
		switch {
		case !ok:
			t.Errorf("%s: missing from output", rel)
		case !bytes.Equal(g, w):
			t.Errorf("%s: output differs from golden (%d bytes, want %d)", rel, len(g), len(w))
		}
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Errorf("%s: unexpected output file", rel)
		}
	}
}

// copyClaudeFixtures copies the Claude parser fixtures (everything but the
// Codex rollouts) into dst.
func copyClaudeFixtures(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() {
			if rel == "codex" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy fixtures: %v", err)
	}
}

// parquetTree reads every parquet file under root, keyed by relative path.
func parquetTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".parquet") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = data
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}
