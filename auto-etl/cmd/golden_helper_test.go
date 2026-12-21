package cmd

import "testing"

// runGoldenSessionETL runs the sessions source over a Claude-only input.
func runGoldenSessionETL(t *testing.T, input, output string) {
	t.Helper()
	inputDir, outputDir = input, output
	t.Cleanup(func() { inputDir, outputDir = "", "" })
	if err := runSessionETL("golden-host", map[string]string{}); err != nil {
		t.Fatalf("runSessionETL: %v", err)
	}
}
