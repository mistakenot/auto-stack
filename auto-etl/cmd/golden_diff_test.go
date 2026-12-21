package cmd

import (
	"bytes"
	"testing"

	"github.com/mistakenot/auto-etl/internal/model"
	"github.com/parquet-go/parquet-go"
)

func encodeSessions(t *testing.T, rows []model.AgentSession, opts ...parquet.WriterOption) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := parquet.NewGenericWriter[model.AgentSession](&buf, opts...)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The golden comparison ignores created_by and nothing else: the CI failure on
// #175 was created_by alone (parquet-go reads it from the build info), while a
// change to any written value must still fail.
func TestDiffParquetIgnoresOnlyCreatedBy(t *testing.T) {
	rows := []model.AgentSession{{ID: "s1", Agent: "claude", Year: 2026, Month: 1, TranscriptFull: "hello"}}
	base := encodeSessions(t, rows, parquet.CreatedBy("parquet-go", "0.30.1", ""))

	if d := diffParquet(encodeSessions(t, rows, parquet.CreatedBy("github.com/parquet-go/parquet-go", "", "")), base); d != "" {
		t.Errorf("a created_by difference must be ignored, got: %s", d)
	}

	changed := []model.AgentSession{{ID: "s1", Agent: "claude", Year: 2026, Month: 1, TranscriptFull: "hellO"}}
	if d := diffParquet(encodeSessions(t, changed, parquet.CreatedBy("parquet-go", "0.30.1", "")), base); d == "" {
		t.Error("a changed row value must be reported")
	}

	kv := encodeSessions(t, rows, parquet.CreatedBy("parquet-go", "0.30.1", ""), parquet.KeyValueMetadata("k", "v"))
	if d := diffParquet(kv, base); d == "" {
		t.Error("changed footer metadata other than created_by must be reported")
	}
}
