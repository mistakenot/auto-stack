package cmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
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
		default:
			if diff := diffParquet(g, w); diff != "" {
				t.Errorf("%s: output differs from golden: %s", rel, diff)
			}
		}
	}
	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Errorf("%s: unexpected output file", rel)
		}
	}
}

// diffParquet compares two parquet files and describes the first difference,
// or returns "" when they match.
//
// Everything before the footer — every data page, dictionary, column index and
// offset index — must be byte-identical. The footer (the thrift FileMetaData) is
// decoded and compared field by field with one exception: created_by. parquet-go
// fills that from debug.ReadBuildInfo(), so it reads
// "github.com/parquet-go/parquet-go version 0.30.1(build )" where the module is
// in the build info's deps and the bare module path where it is not (CI), a
// 23-byte difference that says nothing about the Sessions written.
func diffParquet(got, want []byte) string {
	gBody, gMeta, err := splitParquet(got)
	if err != nil {
		return "output: " + err.Error()
	}
	wBody, wMeta, err := splitParquet(want)
	if err != nil {
		return "golden: " + err.Error()
	}
	if !bytes.Equal(gBody, wBody) {
		return fmt.Sprintf("data before the footer differs (%d bytes, want %d)", len(gBody), len(wBody))
	}
	gMeta.CreatedBy, wMeta.CreatedBy = "", ""
	if !reflect.DeepEqual(gMeta, wMeta) {
		return fmt.Sprintf("footer metadata differs (other than created_by):\n got  %+v\n want %+v", gMeta, wMeta)
	}
	return ""
}

// splitParquet returns a parquet file's bytes before the footer and its decoded
// footer metadata.
func splitParquet(data []byte) ([]byte, format.FileMetaData, error) {
	var md format.FileMetaData
	// Layout: ... | footer (thrift) | 4-byte LE footer length | "PAR1"
	if len(data) < 12 || string(data[len(data)-4:]) != "PAR1" {
		return nil, md, errors.New("not a parquet file")
	}
	footerLen := int(binary.LittleEndian.Uint32(data[len(data)-8:]))
	start := len(data) - 8 - footerLen
	if start < 4 {
		return nil, md, fmt.Errorf("footer length %d out of range", footerLen)
	}
	f, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, md, err
	}
	return data[:start], *f.Metadata(), nil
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
