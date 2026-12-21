package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mistakenot/auto-etl/internal/parser"
)

// runGoldenSessionETL runs the sessions source as a default run would — every
// agent selected — over a Claude input and a Codex tree built from the
// committed rollout fixtures. Codex has no parser yet, so the output must be
// exactly the Claude-only golden.
func runGoldenSessionETL(t *testing.T, input, output, codexFixtures string) {
	t.Helper()
	codexRoot := filepath.Join("codex", "sessions")
	buildCodexTree(t, codexFixtures, codexRoot)

	prevIn, prevCodex, prevOut := inputDir, codexInputDir, outputDir
	inputDir, codexInputDir, outputDir = input, codexRoot, output
	t.Cleanup(func() { inputDir, codexInputDir, outputDir = prevIn, prevCodex, prevOut })

	agents, err := parseAgentFlag(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runSessionETL("golden-host", map[string]string{}, sessionSources(agents)); err != nil {
		t.Fatalf("runSessionETL: %v", err)
	}
}

// buildCodexTree copies every committed rollout fixture (laid out per
// scenario) under dst/2026/01/01/, the layout Codex writes.
func buildCodexTree(t *testing.T, fixtures, dst string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(fixtures, "*", "rollout-*.jsonl"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no Codex fixtures under %s: %v", fixtures, err)
	}
	day := filepath.Join(dst, "2026", "01", "01")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(day, filepath.Base(m)), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files, err := parser.Discover([]parser.Source{parser.CodexSource(dst)})
	if err != nil || len(files) != len(matches) {
		t.Fatalf("Codex tree: discovered %d of %d rollouts (err %v)", len(files), len(matches), err)
	}
}
