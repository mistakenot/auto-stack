// Package sync implements the native skill sync engine's network-planning half:
// phase A planning (dedupe, cache-satisfied skip, locked materialization, intent
// reconciliation), phase B parallel fetch (bounded worker pool behind the trust
// gate, isolated per-repo failure), and the float-then-render update engine.
//
// It drives 009's cache/transport/trust substrate and 032's lock/skills.yaml
// schemas; it never re-implements their logic. This half is independent of the
// render *output* — it works purely on the resolved work-list. Phases 4 and 5
// build the process/manifest/journal layers on top of the types defined here.
package sync

import (
	"fmt"
	"os"
	"strings"
	stdsync "sync"

	"github.com/mistakenot/auto-skill/internal/ownership"
	"github.com/mistakenot/auto-skill/internal/skill"
	"github.com/mistakenot/auto-skill/internal/trace"
	"github.com/mistakenot/auto-skill/internal/transport"
)

// DefaultJobs is the fetch worker-pool size when Options.Jobs is unset.
const DefaultJobs = 8

// Options configures a sync/update run. Phases 4 and 5 extend this struct with
// their process/journal fields; keep field names stable for those consumers.
type Options struct {
	Check          bool     // offline CI gate (sync): plan only, no network, write nothing
	Locked         bool     // force locked materialization (no float, even if auto_update)
	NoUpdate       bool     // do not advance floating specs this run
	Targets        []string // restrict to these skill names (empty = all)
	Jobs           int      // fetch worker-pool size (default DefaultJobs)
	AutoUpdate     bool     // float floating specs (effective skills.yaml auto_update)
	Update         bool     // explicit `auto skill update` verb: a name scope still floats (only the named entries' lock rows move)
	TrustRequested bool     // pass-through to the trust gate
	IsTTY          bool     // trust-gate interactive context
	Force          bool     // overwrite a foreign-dir collision instead of refusing (AC-4)
	As             string   // TODO(phase 6): rename the incoming skill on a collision (--as); unused in phase 2
	Trace          *trace.Logger
}

func (o Options) jobs() int {
	if o.Jobs > 0 {
		return o.Jobs
	}
	return DefaultJobs
}

// Action classifies what phase A decided for a single skill.
type Action string

const (
	// ActionUpToDate: the target commit's objects are already cached; no work.
	ActionUpToDate Action = "up_to_date"
	// ActionMaterialize: a pinned target commit is missing and must be fetched
	// (its exact objects) in phase B — no ref re-resolution.
	ActionMaterialize Action = "materialize"
	// ActionResolve: a floating spec was re-resolved to a new commit.
	ActionResolve Action = "resolve"
	// ActionIntentChanged: skills.yaml's version differs from the lock and
	// auto_update is off — reported, lock left untouched.
	ActionIntentChanged Action = "intent_changed"
	// ActionUnavailable: a pinned commit is gone upstream / unfetchable.
	ActionUnavailable Action = "unavailable"
	// ActionError: planning failed for this skill (bad URL, trust, open).
	ActionError Action = "error"
)

// SkillPlan is the resolved per-skill work item produced by phase A.
type SkillPlan struct {
	Name         string `json:"name"`
	Repo         string `json:"repo"` // dedupe key (canonical URL)
	URL          string `json:"url"`
	Subpath      string `json:"subpath,omitempty"`
	VersionSpec  string `json:"version_spec"`  // effective spec acted on (intent or lock)
	LockSpec     string `json:"lock_spec"`     // the lock's recorded version_spec
	LockedCommit string `json:"locked_commit"` // commit currently pinned in the lock
	TargetCommit string `json:"target_commit"` // commit after planning
	Action       Action `json:"action"`
	LockRewrite  bool   `json:"lock_rewrite,omitempty"` // lock entry should be rewritten
	Cached       bool   `json:"cached"`                 // target objects present offline
	Warning      string `json:"warning,omitempty"`      // e.g. tag force-move
	Message      string `json:"message,omitempty"`      // human note
	Err          error  `json:"-"`                      // set for error/unavailable actions
}

// RepoTarget is one distinct repo plus the commits phase B must materialize.
type RepoTarget struct {
	Key          string                  `json:"key"`
	URL          string                  `json:"url"`
	CanonicalURL string                  `json:"canonical_url"`
	CacheID      transport.CacheIdentity `json:"-"`
	Endpoint     string                  `json:"endpoint"`
	Commits      []string                `json:"commits"` // distinct pinned commits to ensure present
}

// Plan is phase A's resolved work-list. Skills is the full per-skill decision
// set; Repos is the distinct set of repos needing a phase-B fetch.
type Plan struct {
	Skills  []SkillPlan  `json:"skills"`
	Plugins []PluginPlan `json:"plugins,omitempty"` // per-plugin unit decisions (members also appear in Skills)
	Repos   []RepoTarget `json:"repos"`
	Errors  []error      `json:"-"` // planning-time errors (unavailable, trust, bad URL)
}

// HasErrors reports whether any planning-time error was collected.
func (p *Plan) HasErrors() bool { return len(p.Errors) > 0 }

// planMode is the internal resolution mode shared by Plan and Update.
type planMode struct {
	offline   bool // no network: do not clone or fetch (sync --check)
	floatRefs bool // re-resolve latest/branch: to newest upstream
	floatTags bool // also re-resolve tag: specs (explicit update only)
	rewrite   bool // mark lock entries for rewrite when the commit/spec changes
}

// ── orchestrator ────────────────────────────────────────────────────────

// StaleItem is one target/skill that `sync --check` found out of date. Reason
// is "stale_by_render" (on-disk tree digest differs from the expected
// skill_version, or the dir is absent) or "stale_by_intent" (skills.yaml's
// declared version differs from the lock and auto_update is off).
type StaleItem struct {
	Target string `json:"target,omitempty"`
	Skill  string `json:"skill"`
	Reason string `json:"reason"`
	OnDisk string `json:"on_disk,omitempty"`
	Want   string `json:"want,omitempty"`
}

// Result is the JSON-serializable outcome of a sync/check run. Phase 6's CLI
// emits it on stdout and maps it to an exit code via ExitCode(): any Errors, or
// (under --check) any Stale entry, exits non-zero; a token-budget overflow is a
// Warning only and exits zero.
type Result struct {
	Mode            string      `json:"mode"`  // "sync" | "check"
	Check           bool        `json:"check"` // offline dry-run gate
	Locked          bool        `json:"locked"`
	Recovered       bool        `json:"recovered"`        // a pending journal was recovered at startup
	DesiredComplete bool        `json:"desired_complete"` // false → pruning suppressed (failed fetch / errors)
	ScopedSkills    []string    `json:"scoped_skills,omitempty"`
	Plan            []SkillPlan `json:"plan"`
	ReposFetched    []string    `json:"repos_fetched,omitempty"`
	Installs        []Install   `json:"installs"`
	Written         []string    `json:"written,omitempty"`
	Skipped         []string    `json:"skipped,omitempty"`
	Pruned          []string    `json:"pruned,omitempty"`    // target/skill of each deleted orphan
	Conflicts       []Conflict  `json:"conflicts,omitempty"` // desired names colliding with foreign dirs
	Stale           []StaleItem `json:"stale,omitempty"`
	ManifestWritten bool        `json:"manifest_written"`
	LockRewritten   bool        `json:"lock_rewritten"`
	ReceiptsPath    string      `json:"receipts_path,omitempty"`
	Warnings        []string    `json:"warnings,omitempty"`
	Errors          []string    `json:"errors,omitempty"`
}

// ExitCode is the process exit code phase 6 applies: non-zero when any error
// was collected, or when --check found a stale target. A clean run (including
// one with only advisory warnings) returns 0.
func (r *Result) ExitCode() int {
	if len(r.Errors) > 0 {
		return 1
	}
	if r.Check && len(r.Stale) > 0 {
		return 1
	}
	return 0
}

// Run is the sync/update orchestrator. It recovers any pending journal, plans
// (phase A), fetches (phase B, skipped under --check), processes (phase C), then
// runs the journaled crash-consistent commit (skipped under --check). The error
// return is reserved for orchestration-level failures (unreadable config,
// recovery failure, manifest validation, a failed commit); per-skill / per-repo
// issues are collected in Result.Errors and drive the exit code, not the error.
func Run(env skill.Env, opts Options) (*Result, error) {
	tr := opts.Trace
	doneRun := trace.Spanf(tr, "sync run check=%t locked=%t no_update=%t auto_update=%t targets=%d jobs=%d",
		opts.Check, opts.Locked, opts.NoUpdate, opts.AutoUpdate, len(opts.Targets), opts.jobs())
	defer doneRun("")

	// A name scope always covers a plugin whole (naming a member or the plugin
	// selects every member), so a scoped run never splits a plugin's commit.
	if len(opts.Targets) > 0 {
		opts.Targets = ExpandTargets(env, opts.Targets)
	}

	// --target is a scoped partial/repair op: it implies --locked so it never
	// floats or advances the project-wide lock. The explicit `auto skill update
	// <name>` verb is the one scoped run that must float — only the named
	// entries' lock rows are rewritten, so the project-wide lock still does not
	// advance.
	if len(opts.Targets) > 0 && !(opts.Update && opts.AutoUpdate) {
		opts.Locked = true
		trace.Logf(tr, "sync target scope implies locked targets=%v", opts.Targets)
	}

	result := &Result{
		Mode:         modeString(opts.Check),
		Check:        opts.Check,
		Locked:       opts.Locked,
		ScopedSkills: append([]string(nil), opts.Targets...),
	}

	// Lock-deletion guard (H5): a project-wide `sync --locked` with a missing or
	// empty lock but a populated manifest would prune every rendered target — a
	// silent, destructive outcome for the common "lock lost to a merge conflict"
	// case. Refuse unless --force. (A scoped --target run only touches its named
	// skills, so it is exempt; --check writes nothing.)
	if opts.Locked && !opts.Check && !opts.Force && len(opts.Targets) == 0 {
		if gErr := guardLockedPrune(env); gErr != nil {
			trace.Logf(tr, "sync locked prune guard tripped: %v", gErr)
			return result, gErr
		}
	}

	// Startup recovery. Under --check (offline, writes nothing) we never run the
	// writing recovery; instead a pending journal is reported as an error so the
	// gate fails until a real `sync` reconciles it.
	if opts.Check {
		done := trace.Spanf(tr, "sync check pending journal")
		if journalPending(env) {
			result.Errors = append(result.Errors,
				"pending sync journal detected; run `auto skill sync` to recover before checking")
		}
		done("pending_errors=%d", len(result.Errors))
	} else {
		done := trace.Spanf(tr, "sync recover journal")
		recovered, err := recoverJournal(env)
		if err != nil {
			done("error=%v", err)
			return result, fmt.Errorf("recover pending sync journal: %w", err)
		}
		result.Recovered = recovered
		done("recovered=%t", recovered)
	}

	// Phase A — plan.
	done := trace.Spanf(tr, "sync phase A build plan")
	plan, err := BuildPlan(env, opts)
	if err != nil {
		done("error=%v", err)
		return result, err
	}
	done("skills=%d repos=%d errors=%d", len(plan.Skills), len(plan.Repos), len(plan.Errors))
	result.Plan = plan.Skills
	for _, e := range plan.Errors {
		result.Errors = append(result.Errors, e.Error())
	}

	// Phase B — fetch (skipped under --check, which is offline).
	fetch := &FetchResult{}
	if !opts.Check {
		done = trace.Spanf(tr, "sync phase B fetch repos=%d", len(plan.Repos))
		fetch, err = Fetch(env, plan, opts)
		if err != nil {
			done("error=%v", err)
			return result, err
		}
		done("fetched=%d failed=%d", len(fetch.Fetched), len(fetch.Failed))
		result.ReposFetched = append(result.ReposFetched, fetch.Fetched...)
		for _, f := range fetch.Failed {
			result.Errors = append(result.Errors, f.Error())
		}
	} else {
		trace.Logf(tr, "sync phase B fetch skipped check=true")
	}

	// The desired set is complete only when nothing errored or failed to fetch;
	// an incomplete set suppresses pruning (recorded in the journal for T5).
	desiredComplete := !plan.HasErrors() && !fetch.HasErrors()

	// Phase C — process (pure: render + on-disk-digest compare, no writes).
	done = trace.Spanf(tr, "sync phase C process")
	proc, err := Process(env, plan, fetch, opts)
	if err != nil {
		if proc != nil {
			for _, e := range proc.Errors {
				result.Errors = append(result.Errors, e.Error())
			}
		}
		done("error=%v", err)
		return result, err
	}
	done("targets=%d staged=%d installs=%d warnings=%d errors=%d",
		len(proc.Targets), len(proc.Staged), len(proc.Installs), len(proc.Warnings), len(proc.Errors))
	for _, e := range proc.Errors {
		result.Errors = append(result.Errors, e.Error())
		desiredComplete = false
	}
	result.Warnings = append(result.Warnings, proc.Warnings...)
	result.Installs = proc.Installs
	result.DesiredComplete = desiredComplete

	// ── ownership pass (T5): classify the on-disk dirs against the previously
	// managed set (the OLD on-disk manifest) + this machine's receipts, detect
	// foreign-dir collisions, and plan the receipt-gated orphan prunes. This is
	// read-only; the deletions ride the journaled commit below (or, under --check,
	// are merely reported). The desired set is exactly what sync WILL manage this
	// run — the staged skill names.
	desired := desiredSetFromStaged(proc.Staged)
	done = trace.Spanf(tr, "sync ownership scan desired=%d", len(desired))
	inputs, err := ScanOwnership(env, desired)
	if err != nil {
		done("error=%v", err)
		return result, fmt.Errorf("scan target ownership: %w", err)
	}
	manifestSkills := 0
	if inputs.Manifest != nil {
		manifestSkills = len(inputs.Manifest.Skills)
	}
	receiptEntries := 0
	for _, receipts := range inputs.Receipts {
		receiptEntries += len(receipts)
	}
	targetEntries := 0
	for _, target := range inputs.Targets {
		targetEntries += len(target.Dirs)
	}
	done("manifest_skills=%d receipt_entries=%d target_dirs=%d", manifestSkills, receiptEntries, targetEntries)
	verdicts := ownership.Classify(inputs)
	conflicts := detectForeignCollisions(desired, verdicts)
	result.Conflicts = conflicts
	trace.Logf(tr, "sync ownership classified verdicts=%d conflicts=%d", len(verdicts), len(conflicts))

	// AC-4: a desired name landing on a foreign dir is a hard refusal unless
	// --force overwrites it. Without --force we report the conflict, drop the
	// colliding install so the swap never touches the foreign dir, and treat the
	// desired set as unrealized → pruning is suppressed for this run.
	if len(conflicts) > 0 && !opts.Force {
		for _, c := range conflicts {
			result.Errors = append(result.Errors, conflictMessage(c))
			if !opts.Check {
				proc.Installs = removeInstall(proc.Installs, c.Target, c.Skill)
			}
			// The manifest must not claim a target dir this run refused to write:
			// a managed_skills row for the foreign dir would make the NEXT sync
			// classify it as managed-unestablished instead of foreign, silently
			// bypassing this guard and overwriting the user's hand-written skill.
			disownManifestTarget(proc.Manifest, c.Target, c.Skill)
		}
		desiredComplete = false
		result.DesiredComplete = desiredComplete
		result.Installs = proc.Installs
	}

	// A scoped (`--target`) run stages only the named skills, so every other
	// managed skill would classify as a (false) orphan. Restrict pruning to the
	// targeted set so a partial sync never reaps non-targeted renders; a full
	// sync (no targets → nil scope) prunes every receipt-gated orphan as before.
	pruneScope := normalizeNames(opts.Targets)
	done = trace.Spanf(tr, "sync plan prunes")
	prunes := planPrune(verdicts, proc.Targets, desiredComplete, pruneScope)
	done("prunes=%d desired_complete=%t", len(prunes), desiredComplete)

	// --check — offline dry-run: report stale + would-be prunes, write nothing.
	if opts.Check {
		done = trace.Spanf(tr, "sync compute stale")
		result.Pruned = prunedNames(prunes)
		result.Stale = computeStale(plan, proc)
		done("stale=%d pruned=%d", len(result.Stale), len(result.Pruned))
		return result, nil
	}

	// Build the lock only when the plan marks a rewrite (a locked / --target run
	// never does — the "lock unchanged" contract).
	var lock *skill.Lock
	if planWantsLockRewrite(plan) {
		done = trace.Spanf(tr, "sync rebuild lock")
		lock, err = buildUpdatedLock(env, plan)
		if err != nil {
			done("error=%v", err)
			return result, fmt.Errorf("rebuild lock: %w", err)
		}
		done("entries=%d", len(lock.Skills))
	} else {
		trace.Logf(tr, "sync lock rewrite skipped")
	}

	// Journaled commit.
	done = trace.Spanf(tr, "sync journaled commit installs=%d prunes=%d", len(proc.Installs), len(prunes))
	out, err := commit(commitInput{
		env:             env,
		installs:        proc.Installs,
		staged:          stagedByName(proc.Staged),
		manifest:        proc.Manifest,
		lock:            lock,
		prunes:          prunes,
		desiredComplete: desiredComplete,
	}, faultNone)
	if err != nil {
		done("error=%v", err)
		return result, fmt.Errorf("journaled commit failed: %w", err)
	}
	done("written=%d skipped=%d pruned=%d manifest=%t lock=%t",
		len(out.Written), len(out.Skipped), len(out.Pruned), out.ManifestWritten, out.LockRewritten)
	result.Written = out.Written
	result.Skipped = out.Skipped
	result.Pruned = out.Pruned
	result.ManifestWritten = out.ManifestWritten
	result.LockRewritten = out.LockRewritten
	result.ReceiptsPath = out.ReceiptsPath
	return result, nil
}

// guardLockedPrune returns a non-nil error when a project-wide `sync --locked`
// would destructively prune targets because the lock was lost. The lost-lock
// signature is: the lock is missing or empty (so it pins nothing), yet skills.yaml
// still declares vendored skills that are neither authored nor locked — exactly
// the stale-skill-refs CheckStaleSkillRefs reports. Those are pins the deleted
// lock used to hold, and a --locked prune would delete their still-wanted targets.
//
// It deliberately does NOT trip for the benign cases that also leave an empty
// lock: an authored-only project (its skills live under ./skills, so they are not
// stale) or a `remove` that dropped the entry from skills.yaml too (no longer
// declared). A corrupt lock or a genuine read error is left to the normal
// pipeline to surface precisely.
func guardLockedPrune(env skill.Env) error {
	lockEmpty := false
	data, err := env.LoadLockFile()
	switch {
	case err != nil:
		if !os.IsNotExist(err) {
			return nil // real read error → let the normal path report it
		}
		lockEmpty = true
	default:
		lock, perr := skill.ParseLock(data)
		if perr != nil {
			return nil //nolint:nilerr // intentional: a corrupt lock is reported precisely by the normal pipeline, not this guard
		}
		lockEmpty = len(lock.Skills) == 0
	}
	if !lockEmpty {
		return nil
	}
	stale, serr := skill.CheckStaleSkillRefs(env)
	if serr != nil || len(stale) == 0 {
		return nil //nolint:nilerr // intentional: an unreadable skills.yaml means we cannot prove a lost lock, so do not block
	}
	names := make([]string, 0, len(stale))
	for _, d := range stale {
		names = append(names, d.Field)
	}
	return fmt.Errorf(
		"refusing to sync --locked: lock.json is missing or empty but skills.yaml still declares %d vendored skill(s) it no longer pins (%s); this would prune their rendered targets. Restore the lock (e.g. `git checkout .auto/skills/lock.json`) or pass --force to proceed",
		len(stale), strings.Join(names, ", "))
}

func modeString(check bool) string {
	if check {
		return "check"
	}
	return "sync"
}

// computeStale derives the --check stale set: any would-be write is stale by
// render; any intent-changed plan entry is stale by intent.
func computeStale(plan *Plan, proc *ProcessResult) []StaleItem {
	var stale []StaleItem
	for _, inst := range proc.Installs {
		if inst.Action == InstallWrite {
			stale = append(stale, StaleItem{
				Target: inst.Target,
				Skill:  inst.Skill,
				Reason: "stale_by_render",
				OnDisk: inst.OnDisk,
				Want:   inst.Want,
			})
		}
	}
	for i := range plan.Skills {
		if plan.Skills[i].Action == ActionIntentChanged {
			stale = append(stale, StaleItem{Skill: plan.Skills[i].Name, Reason: "stale_by_intent"})
		}
	}
	return stale
}

// desiredSetFromStaged builds the set of skill names sync will manage this run —
// exactly the staged (rendered) skills. The prune pass classifies every other
// managed-but-not-desired dir as an orphan candidate.
func desiredSetFromStaged(staged []*StagedSkill) map[string]bool {
	out := make(map[string]bool, len(staged))
	for _, s := range staged {
		out[s.Name] = true
	}
	return out
}

// removeInstall returns installs with the (target style, skill) entry dropped, so
// a refused foreign-dir collision never reaches the swap.
// disownManifestTarget drops name from target's managed_skills row so the
// manifest never records ownership of a dir sync did not write (a refused
// foreign collision). The skills map entry is left alone: other targets may
// still legitimately manage the same skill.
func disownManifestTarget(m *skill.Manifest, target, name string) {
	if m == nil {
		return
	}
	mt, ok := m.Targets[target]
	if !ok || mt.ManagedSkills == nil {
		return
	}
	delete(mt.ManagedSkills, name)
	m.Targets[target] = mt
}

func removeInstall(installs []Install, target, name string) []Install {
	out := installs[:0:0]
	for _, in := range installs {
		if in.Target == target && in.Skill == name {
			continue
		}
		out = append(out, in)
	}
	return out
}

// prunedNames renders the planned prunes as "target/skill" strings (used for the
// --check would-be-prune report; the committed run reports the commit outcome).
func prunedNames(prunes []journalPrune) []string {
	if len(prunes) == 0 {
		return nil
	}
	out := make([]string, 0, len(prunes))
	for _, p := range prunes {
		out = append(out, p.Target+"/"+p.Skill)
	}
	return out
}

func stagedByName(staged []*StagedSkill) map[string]*StagedSkill {
	out := make(map[string]*StagedSkill, len(staged))
	for _, s := range staged {
		out[s.Name] = s
	}
	return out
}

// planWantsLockRewrite reports whether any planned skill floated to a new commit
// the plan marked for a lock rewrite.
func planWantsLockRewrite(plan *Plan) bool {
	for i := range plan.Skills {
		if plan.Skills[i].LockRewrite {
			return true
		}
	}
	for i := range plan.Plugins {
		if plan.Plugins[i].LockRewrite {
			return true
		}
	}
	return false
}

// buildUpdatedLock applies the plan's resolved commits onto the existing lock
// for the entries marked LockRewrite, leaving every other entry byte-stable.
func buildUpdatedLock(env skill.Env, plan *Plan) (*skill.Lock, error) {
	lock, err := loadLock(env)
	if err != nil {
		return nil, err
	}
	applyPluginPlans(lock, plan)
	for i := range plan.Skills {
		sp := plan.Skills[i]
		if !sp.LockRewrite {
			continue
		}
		entry, ok := lock.Skills[sp.Name]
		if !ok {
			continue
		}
		// Ref and State move with the commit, exactly as add and the plugin
		// float write them; leaving them behind pinned the pre-float sha in ref
		// and kept migrated entries "unresolved" after they had resolved.
		entry.Commit = sp.TargetCommit
		entry.Ref = sp.TargetCommit
		entry.State = "resolved"
		entry.VersionSpec = sp.VersionSpec
		lock.Skills[sp.Name] = entry
	}
	return lock, nil
}

// boundedRun runs fn over items with at most jobs concurrent workers. The
// returned slice is index-aligned with items; a nil entry means success.
func boundedRun[T any](jobs int, items []T, fn func(T) error) []error {
	if jobs < 1 {
		jobs = 1
	}
	errs := make([]error, len(items))
	sem := make(chan struct{}, jobs)
	var wg stdsync.WaitGroup
	for i := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[idx] = fn(items[idx])
		}(i)
	}
	wg.Wait()
	return errs
}
