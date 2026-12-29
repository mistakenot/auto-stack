package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestRunUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"nope"},
		{"staged", "extra"},
		{"tracked", "extra"},
		{"files"},
		{"rules", "--format", "yaml"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, strings.NewReader(""), &out, &errb); code != exitError {
			t.Errorf("run(%q) = %d, want %d", args, code, exitError)
		}
		if errb.Len() == 0 {
			t.Errorf("run(%q) printed no error", args)
		}
	}
}

func TestRunFilesFromStdin(t *testing.T) {
	// An invented private key header, split so this file does not match.
	in := "subject line\n\n-----BEGIN " + "EC PRIVATE KEY-----\n"
	var out, errb bytes.Buffer
	code := run([]string{"files", "--format", "json", "--name", "COMMIT_EDITMSG", "-"}, strings.NewReader(in), &out, &errb)
	if code != exitFindings {
		t.Fatalf("exit %d, want %d; stderr %s", code, exitFindings, errb.String())
	}
	var got struct {
		Findings []struct {
			Path string
			Line int
			Rule string
		}
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out.String())
	}
	if len(got.Findings) != 1 || got.Findings[0].Path != "COMMIT_EDITMSG" || got.Findings[0].Line != 3 || got.Findings[0].Rule != "private-key" {
		t.Fatalf("findings = %+v", got.Findings)
	}

	out.Reset()
	if code := run([]string{"files", "-"}, strings.NewReader("all clear\n"), &out, &errb); code != exitClean {
		t.Fatalf("clean input: exit %d", code)
	}
	if !strings.Contains(out.String(), "no secrets found") {
		t.Errorf("clean text output = %q", out.String())
	}
}

func TestRunRulesJSON(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"rules", "--format", "json"}, nil, &out, &errb); code != exitClean {
		t.Fatalf("exit %d", code)
	}
	var got struct{ Rules []struct{ ID, Kind string } }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Rules) < 10 {
		t.Fatalf("rules JSON: %v %+v", err, got)
	}
}
