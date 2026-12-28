package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
)

// TestDiagnoseReadonly: the readonly check appears only when a registered
// Project uses readonly, and a Host that cannot do it fails with the probe's
// reason and a fix. unshare is a stub, so the result does not depend on the
// kernel the test runs on.
func TestDiagnoseReadonly(t *testing.T) {
	for _, tc := range []struct {
		name, unshare string
		readonly      bool
		wantStatus    string // empty: no check
		wantMessage   string
	}{
		{"not used", "exit 1", false, "", ""},
		{"available", ": > writable/probe", true, "ok", "demo/audit"},
		{"unavailable", "echo 'unshare: not permitted' >&2; exit 1", true, "fail", "unshare: not permitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := doctorHome(t)
			bin, repo := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "unshare"), []byte("#!/bin/sh\n"+tc.unshare+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			writeFile(t, filepath.Join(home, ".auto", "projects.json"), `{"projects":[{"id":"demo","name":"demo","path":"`+repo+`"}]}`)
			if err := config.SaveProjectConfig(repo, model.ProjectConfig{ID: "demo", Tasks: map[string]model.TaskDef{
				"audit": {Type: "claude", Prompt: "/audit", Readonly: tc.readonly},
			}}); err != nil {
				t.Fatal(err)
			}

			var got *model.DoctorCheck
			report := Diagnose(context.Background(), baseOptions(t))
			for i := range report.Checks {
				if report.Checks[i].Name == "readonly" {
					got = &report.Checks[i]
				}
			}
			if tc.wantStatus == "" {
				if got != nil {
					t.Fatalf("check = %+v, want none", got)
				}
				return
			}
			if got == nil || got.Status != tc.wantStatus || !strings.Contains(got.Message, tc.wantMessage) || !strings.Contains(got.Message, "demo/audit") {
				t.Fatalf("check = %+v, want %s naming demo/audit and %q", got, tc.wantStatus, tc.wantMessage)
			}
			if (got.Remediation == "") != (tc.wantStatus == "ok") {
				t.Fatalf("remediation = %q for status %s", got.Remediation, got.Status)
			}
		})
	}
}
