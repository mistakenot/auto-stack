package main

import (
	"bytes"
	"os/exec"
	"testing"
)

// `auto watch task run` documents that it exits with the task's own exit code.
// The merged binary maps an error to a code through exitCoder, so watch's
// error must implement it or every failure collapses to 1.
func TestWatchTaskRunKeepsTheTasksExitCode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)
	run := func(args ...string) error {
		var stdout, stderr bytes.Buffer
		root := newRootCmd(&stdout, &stderr)
		root.SetArgs(append([]string{"watch"}, args...))
		return root.Execute()
	}
	for _, args := range [][]string{
		{"init", "--project-id", "demo"},
		{"task", "create", "--id", "broken", "--bash", "exit 7"},
	} {
		if err := run(args...); err != nil {
			t.Fatalf("auto watch %v: %v", args, err)
		}
	}
	err := run("task", "run", "--id", "broken")
	if err == nil {
		t.Fatal("task run of a task that exits 7 succeeded")
	}
	if got := exitCodeFor(err); got != 7 {
		t.Fatalf("exit code = %d, want the task's own 7", got)
	}
}
