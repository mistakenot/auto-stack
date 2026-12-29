package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var bin string

// TestMain builds the command once, as the rpcserver binary-tier tests do.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fakegithub-bin-")
	if err != nil {
		panic(err)
	}
	bin = filepath.Join(dir, "fakegithub")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		panic("build fakegithub: " + err.Error() + "\n" + string(out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// TestBinary runs the command the way the harness will: start, read where it
// listens, drive it over HTTP, stop it with SIGTERM.
func TestBinary(t *testing.T) {
	cmd := exec.Command(bin, "--addr", "127.0.0.1:0", "--clock", "fixed", "--repo", "octo/demo")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	var ready struct{ URL, Control string }
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read the ready line: %v", err)
	}
	if err := json.Unmarshal(line, &ready); err != nil {
		t.Fatalf("ready line %q: %v", line, err)
	}

	post, err := http.Post(ready.Control+"/repos/octo/demo/pulls", "application/json", strings.NewReader(`{"title":"t","head":"h"}`))
	if err != nil {
		t.Fatal(err)
	}
	post.Body.Close()
	resp, err := http.Get(ready.URL + "/repos/octo/demo/pulls")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if post.StatusCode != http.StatusOK || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"created_at":"2026-01-01T00:00:01Z"`) {
		t.Errorf("open: %d; list: %d %s", post.StatusCode, resp.StatusCode, body)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("exit after SIGTERM: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("still running 10s after SIGTERM")
	}
}

func TestBadFlags(t *testing.T) {
	for _, args := range [][]string{{"--clock", "lunar"}, {"--repo", "noslash"}, {"extra"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "fakegithub:") {
			t.Errorf("%v: err %v, output %s", args, err, out)
		}
	}
}
