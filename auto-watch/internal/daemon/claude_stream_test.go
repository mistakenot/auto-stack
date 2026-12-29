package daemon_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

const streamAnswer = `{"type":"result","is_error":true,"result":"the answer"}` + "\n"

// However a claude run ends, its answer is in output.log, once. A record that
// cannot be read or copied never changes how the run ends.
func TestClaudeAnswerReachesTheOutputLog(t *testing.T) {
	// asDir puts a folder where a file is expected, so using the file fails.
	asDir := func(t *testing.T, path string) {
		t.Helper()
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExit := func(t *testing.T, runDir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(runDir, backend.ExitCodeFile), []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		end        func(t *testing.T, clk *testClock, svc *daemon.Service, runDir string)
		wantReason string
		wantLog    string // empty: no answer, and a warning instead
	}{
		"exited": {
			end: func(t *testing.T, _ *testClock, _ *daemon.Service, runDir string) {
				writeExit(t, runDir)
			},
			wantReason: "exit_nonzero", wantLog: "the answer\n",
		},
		"timed out after its answer": {
			end: func(_ *testing.T, clk *testClock, _ *daemon.Service, _ string) {
				clk.advance(3 * time.Hour)
			},
			wantReason: "timed_out", wantLog: "the answer\n",
		},
		"force cleaned": {
			end: func(t *testing.T, _ *testClock, svc *daemon.Service, _ string) {
				if err := svc.Clean(t.Context(), true); err != nil {
					t.Fatal(err)
				}
			},
			wantReason: "cancelled", wantLog: "the answer\n",
		},
		"stream unreadable": {
			end: func(t *testing.T, _ *testClock, _ *daemon.Service, runDir string) {
				if err := os.Remove(filepath.Join(runDir, runner.StreamFile)); err != nil {
					t.Fatal(err)
				}
				asDir(t, filepath.Join(runDir, runner.StreamFile))
				writeExit(t, runDir)
			},
			wantReason: "exit_nonzero",
		},
		"log unwritable": {
			end: func(t *testing.T, _ *testClock, _ *daemon.Service, runDir string) {
				asDir(t, filepath.Join(runDir, "output.log"))
				writeExit(t, runDir)
			},
			wantReason: "exit_nonzero",
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := testutil.NewEnv(t)
			repo := env.NewRepo("demo")
			db := newTestStore(t)
			clk := newClock()
			svc := daemon.New(db, backend.NewRegistry(&backendtest.Fake{}), nil, clk.now, nil)
			runID, err := svc.Dispatch(t.Context(), &store.ReserveRunInput{
				ProjectID: "demo", ProjectPath: repo, TriggerID: "daily", TriggerType: "cron",
				TaskID: "review", TaskType: "claude", ResourceKey: "cron:daily", StartedAt: clk.now(),
			}, model.TaskDef{Type: "claude", Prompt: "review"})
			if err != nil {
				t.Fatal(err)
			}
			runDir := getRun(t, db, runID).RuntimeDir
			if err := os.WriteFile(filepath.Join(runDir, runner.StreamFile), []byte(streamAnswer), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.end(t, clk, svc, runDir)
			if err := svc.Reap(t.Context()); err != nil {
				t.Fatalf("Reap: %v", err)
			}

			run := getRun(t, db, runID)
			if run.State != model.RunFailed || run.FailureReason != tc.wantReason {
				t.Fatalf("run ended %s, %q; want failed, %q", run.State, run.FailureReason, tc.wantReason)
			}
			warnings, err := db.CountRunEventsByType(t.Context(), runID, "system_warning")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantLog == "" {
				if warnings != 1 {
					t.Fatalf("%d system_warnings, want one: the answer is missing from output.log", warnings)
				}
				return
			}
			if log, _ := os.ReadFile(run.OutputPath); string(log) != tc.wantLog || warnings != 0 {
				t.Fatalf("output.log = %q with %d warnings, want %q and none", log, warnings, tc.wantLog)
			}
			if tc.wantReason == "exit_nonzero" && !strings.Contains(run.ErrorMessage, "the answer") {
				t.Fatalf("error_message = %q, want the answer", run.ErrorMessage)
			}
		})
	}
}
