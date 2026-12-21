package sync

import (
	"bytes"
	"testing"

	"github.com/mistakenot/auto-skill/internal/skill"
)

// The lock's `ref` records the commit the entry was last resolved to: every
// writer (add, add --local, add --plugin, the plugin float) sets ref == commit.
// These tests pin that the skill float path (`auto skill update`, which routes
// through Run with AutoUpdate+Update) keeps `ref` and `state` in step with the
// commit it writes, instead of leaving the pre-float sha behind.
//
// Fixtures are file:// repos: CanonicalizeURL keeps file:// as-is, so this
// exercises the real cache + lock rewrite with a local transport, not https.
// The defect is in the transport-agnostic lock rewrite (buildUpdatedLock).

func lockEntryOf(t *testing.T, env skill.Env, name string) skill.LockEntry {
	t.Helper()
	lock, err := loadLock(env)
	if err != nil {
		t.Fatalf("loadLock: %v", err)
	}
	e, ok := lock.Skills[name]
	if !ok {
		t.Fatalf("lock has no entry %q", name)
	}
	return e
}

// runUpdate mirrors `auto skill update <names...>` (internal/cli/update.go).
func runUpdate(t *testing.T, env skill.Env, names ...string) *Result {
	t.Helper()
	res, err := Run(env, Options{Targets: names, AutoUpdate: true, Update: true})
	if err != nil {
		t.Fatalf("Run(update): %v", err)
	}
	if res.ExitCode() != 0 {
		t.Fatalf("update exit %d, errors=%v", res.ExitCode(), res.Errors)
	}
	return res
}

func TestUpdateFloatRewritesRef(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name string
		spec string
	}{
		{"latest", "latest"},
		{"branch", "branch:main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.git("checkout", "-q", "-B", "main")
			old := f.commitSkill("alpha", "v1")
			newSHA := f.commitSkill("alpha", "v2")

			env := newEnv(t)
			approve(t, env, f.url)
			writeLock(t, env, map[string]skill.LockEntry{
				"alpha": lockEntry(f.url, "alpha", tc.spec, old),
			})
			writeSkillsYAML(t, env, &skill.SkillsYAML{Skills: map[string]skill.SkillConfig{"alpha": {Version: tc.spec}}})

			res := runUpdate(t, env, "alpha")
			if !res.LockRewritten {
				t.Fatal("expected the lock to be rewritten on a float")
			}
			e := lockEntryOf(t, env, "alpha")
			if e.Commit != newSHA {
				t.Fatalf("commit = %s, want %s", short(e.Commit), short(newSHA))
			}
			if e.Ref != e.Commit {
				t.Errorf("ref = %s, want it to follow commit %s (stale pre-float ref %s)", short(e.Ref), short(e.Commit), short(old))
			}
		})
	}
}

// A migrated entry (state "unresolved", no ref/commit) resolved by update must
// come out as a fully resolved entry, not a commit under an "unresolved" state.
func TestUpdateResolvesMigratedEntry(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFixture(t)
	head := f.commitSkill("alpha", "v1")

	env := newEnv(t)
	approve(t, env, f.url)
	writeLock(t, env, map[string]skill.LockEntry{
		"alpha": {Source: f.url, URL: f.url, VersionSpec: "latest", Subpath: "skills/alpha", State: "unresolved"},
	})
	writeSkillsYAML(t, env, &skill.SkillsYAML{Skills: map[string]skill.SkillConfig{"alpha": {Version: "latest"}}})

	runUpdate(t, env, "alpha")
	e := lockEntryOf(t, env, "alpha")
	if e.Commit != head || e.Ref != head || e.State != "resolved" {
		t.Errorf("got commit=%s ref=%q state=%q, want commit=ref=%s state=resolved", short(e.Commit), short(e.Ref), e.State, short(head))
	}
}

// A lock already carrying a stale ref (written by an older binary) is repaired
// by an explicit `update` even when upstream has not moved: the remediation
// doctor prints must actually clear the finding.
func TestUpdateRepairsStaleRefWithoutUpstreamMove(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFixture(t)
	prev := f.commitSkill("alpha", "v1")
	head := f.commitSkill("alpha", "v2")

	env := newEnv(t)
	approve(t, env, f.url)
	stale := lockEntry(f.url, "alpha", "latest", head)
	stale.Ref = prev
	writeLock(t, env, map[string]skill.LockEntry{"alpha": stale})
	writeSkillsYAML(t, env, &skill.SkillsYAML{Skills: map[string]skill.SkillConfig{"alpha": {Version: "latest"}}})

	res := runUpdate(t, env, "alpha")
	if !res.LockRewritten {
		t.Fatal("expected update to rewrite the stale ref")
	}
	e := lockEntryOf(t, env, "alpha")
	if e.Commit != head || e.Ref != head {
		t.Errorf("got commit=%s ref=%s, want both %s", short(e.Commit), short(e.Ref), short(head))
	}
}

// Plain and --locked sync never rewrite the lock just to repair a stale ref:
// the repair is the explicit `update` verb's job (doctor reports it).
func TestLockedSyncLeavesStaleRefAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newFixture(t)
	prev := f.commitSkill("alpha", "v1")
	head := f.commitSkill("alpha", "v2")

	env := newEnv(t)
	approve(t, env, f.url)
	stale := lockEntry(f.url, "alpha", "latest", head)
	stale.Ref = prev
	writeLock(t, env, map[string]skill.LockEntry{"alpha": stale})
	writeSkillsYAML(t, env, &skill.SkillsYAML{Skills: map[string]skill.SkillConfig{"alpha": {Version: "latest"}}})
	before := readLockBytes(t, env)

	for _, opts := range []Options{{Locked: true}, {}} {
		res, err := Run(env, opts)
		if err != nil {
			t.Fatalf("Run(%+v): %v", opts, err)
		}
		if res.LockRewritten {
			t.Errorf("Run(%+v) rewrote the lock", opts)
		}
		if after := readLockBytes(t, env); !bytes.Equal(before, after) {
			t.Errorf("Run(%+v) changed lock.json:\n%s", opts, after)
		}
	}
}
