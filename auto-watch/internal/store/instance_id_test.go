package store_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/mistakenot/auto-watch/internal/store"
)

// TestInstanceIDIsStablePerStore: a store's instance id is generated once,
// survives a reopen, and differs between stores.
func TestInstanceIDIsStablePerStore(t *testing.T) {
	open := func(path string) *store.Store {
		t.Helper()
		db, err := store.Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	pathA := filepath.Join(t.TempDir(), "logs.sqlite")
	a, err := open(pathA).InstanceID()
	if err != nil {
		t.Fatalf("InstanceID: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(a) {
		t.Fatalf("instance id %q is not 16 hex characters", a)
	}
	if again, err := open(pathA).InstanceID(); err != nil || again != a {
		t.Fatalf("reopened store id = %q (err=%v), want the persisted %q", again, err, a)
	}
	b, err := open(filepath.Join(t.TempDir(), "logs.sqlite")).InstanceID()
	if err != nil || b == a {
		t.Fatalf("second store id = %q (err=%v), want one different from %q", b, err, a)
	}

	// A malformed file is an error naming the fix, never a silently new id.
	pathC := filepath.Join(t.TempDir(), "logs.sqlite")
	if err := os.WriteFile(store.InstanceIDPath(pathC), []byte("not-an-id\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := open(pathC).InstanceID(); err == nil {
		t.Fatalf("malformed instance id file was accepted")
	}
}
