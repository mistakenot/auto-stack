package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-shared/bus"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

var quarantineBase = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// minuteStep runs one Tick, waits for workers and Reaps, with the daemon clock
// at quarantineBase + m minutes. It reports whether a new run was dispatched.
func minuteStep(t *testing.T, db *store.Store, service *daemon.Service, clock *time.Time, m int) bool {
	t.Helper()
	ctx := context.Background()
	before := countRuns(t, db)
	*clock = quarantineBase.Add(time.Duration(m) * time.Minute)
	if err := service.Tick(ctx); err != nil {
		t.Fatalf("tick at minute %d failed: %v", m, err)
	}
	service.WaitWorkers()
	if err := service.Reap(ctx); err != nil {
		t.Fatalf("reap at minute %d failed: %v", m, err)
	}
	return countRuns(t, db) > before
}

func failureState(t *testing.T, db *store.Store) (store.TaskFailureState, bool) {
	t.Helper()
	st, found, err := db.GetTaskFailureState(context.Background(), "demo", "failing")
	if err != nil {
		t.Fatalf("GetTaskFailureState: %v", err)
	}
	return st, found
}

// TestBackoffSurvivesDaemonRestart: the failure streak lives in the store, so a
// daemon restarted between every tick (a new Service each minute) still follows
// the exponential schedule instead of retrying on every start.
func TestBackoffSurvivesDaemonRestart(t *testing.T) {
	db := setupBackoffProject(t)
	var clock time.Time
	var dispatched []int
	for m := range 8 {
		service := daemon.New(db, backend.NewRegistry(backendtest.New(1)), nil, func() time.Time { return clock }, nil)
		if minuteStep(t, db, service, &clock, m) {
			dispatched = append(dispatched, m)
		}
	}
	if want := []int{0, 1, 3, 7}; !reflect.DeepEqual(dispatched, want) {
		t.Fatalf("dispatch minutes across restarts:\n got %v\nwant %v", dispatched, want)
	}
	st, found := failureState(t, db)
	if !found || st.ConsecutiveFailures != 4 || !st.LastFailureAt.Equal(quarantineBase.Add(7*time.Minute)) || st.Quarantined() {
		t.Fatalf("stored streak = %+v (found=%v), want 4 failures, last at minute 7, not quarantined", st, found)
	}
}

// TestQuarantineAfterConsecutiveFailures: with the default threshold the 8th
// consecutive failure (minute 127) quarantines the TaskDef. It is reported
// once (Event and bus), no Trigger dispatches it afterwards — not after the
// 64-minute window, not after a daemon restart — quarantine skips add no
// task_backoff noise, and clearing the stored state restores dispatch.
func TestQuarantineAfterConsecutiveFailures(t *testing.T) {
	db := setupBackoffProject(t)
	ctx := context.Background()
	hub := bus.NewHub()
	sink := &collectSink{}
	defer hub.Subscribe(sink)()
	var clock time.Time
	service := daemon.New(db, backend.NewRegistry(backendtest.New(1)), nil, func() time.Time { return clock }, hub)

	var dispatched []int
	for m := range 200 {
		if minuteStep(t, db, service, &clock, m) {
			dispatched = append(dispatched, m)
		}
	}
	if want := []int{0, 1, 3, 7, 15, 31, 63, 127}; !reflect.DeepEqual(dispatched, want) {
		t.Fatalf("dispatch minutes:\n got %v\nwant %v", dispatched, want)
	}
	st, _ := failureState(t, db)
	if st.ConsecutiveFailures != 8 || st.TaskFailures != 8 || !st.QuarantinedAt.Equal(quarantineBase.Add(127*time.Minute)) {
		t.Fatalf("stored streak = %+v, want 8 failures quarantined at minute 127", st)
	}

	events, err := db.ListEvents(ctx, &store.EventFilter{Limit: 10, EventType: "task_quarantined"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("task_quarantined events = %d, want exactly 1", len(events))
	}
	remediation := "auto watch task unquarantine demo failing"
	if ev := events[0]; ev.TaskID != "failing" || ev.ProjectID != "demo" || !strings.Contains(ev.Message, remediation) || ev.Metadata["remediation"] != remediation {
		t.Fatalf("task_quarantined event = %+v, want it to name the TaskDef and the remediation", ev)
	}
	busEvents := sink.byType(bus.TypeWatchTaskQuarantined)
	if len(busEvents) != 1 {
		t.Fatalf("watch.task.quarantined bus events = %d, want exactly 1", len(busEvents))
	}
	var data bus.WatchTaskData
	if err := json.Unmarshal(busEvents[0].Data, &data); err != nil {
		t.Fatalf("unmarshal bus data: %v", err)
	}
	if busEvents[0].Project != "demo" || data.TaskID != "failing" || !strings.Contains(data.Message, remediation) {
		t.Fatalf("bus event = %+v data = %+v, want project demo, task failing, the remediation", busEvents[0], data)
	}

	// A restarted daemon keeps the quarantine, and skips stay silent.
	backoffEvents := eventTypeCount(t, db, "task_backoff")
	restarted := daemon.New(db, backend.NewRegistry(backendtest.New(1)), nil, func() time.Time { return clock }, hub)
	for m := 200; m < 400; m++ {
		if minuteStep(t, db, restarted, &clock, m) {
			t.Fatalf("quarantined TaskDef was dispatched at minute %d", m)
		}
	}
	if got := eventTypeCount(t, db, "task_backoff"); got != backoffEvents {
		t.Fatalf("quarantine skips logged %d task_backoff events, want none", got-backoffEvents)
	}
	if len(sink.byType(bus.TypeWatchTaskQuarantined)) != 1 || eventTypeCount(t, db, "task_quarantined") != 1 {
		t.Fatal("the quarantine was reported again while it held")
	}

	// Unquarantine (what `auto watch task unquarantine` does) restores dispatch
	// on the next tick, with no daemon restart.
	if _, found, err := db.ClearTaskFailureState(ctx, "demo", "failing", clock); err != nil || !found {
		t.Fatalf("ClearTaskFailureState: found=%v err=%v", found, err)
	}
	if !minuteStep(t, db, restarted, &clock, 400) {
		t.Fatal("no dispatch on the tick after unquarantine")
	}
}

// quarantineQuickly returns a Service that quarantines on the 2nd failure, with
// "failing" already quarantined (failures at minutes 0 and 1).
func quarantineQuickly(t *testing.T, db *store.Store, fake *backendtest.Fake, clock *time.Time) *daemon.Service {
	t.Helper()
	service := daemon.New(db, backend.NewRegistry(fake), nil, func() time.Time { return *clock }, nil)
	service.SetQuarantineAfter(2)
	for m := range 2 {
		if !minuteStep(t, db, service, clock, m) {
			t.Fatalf("expected a dispatch at minute %d", m)
		}
	}
	if st, _ := failureState(t, db); !st.Quarantined() {
		t.Fatalf("streak = %+v, want quarantined after 2 failures", st)
	}
	return service
}

// manualRun dispatches "failing" the way the task.run RPC does and reaps it.
func manualRun(t *testing.T, db *store.Store, service *daemon.Service, clock time.Time) model.RunRecord {
	t.Helper()
	ctx := context.Background()
	runID, err := service.Dispatch(ctx, &store.ReserveRunInput{
		ProjectID: "demo", ProjectPath: t.TempDir(), TriggerID: "rpc", TriggerType: "rpc",
		TaskID: "failing", TaskType: "bash", ResourceKey: "rpc:failing", StartedAt: clock,
	}, model.TaskDef{Type: "bash", Command: "exit 1"})
	if err != nil {
		t.Fatalf("manual Dispatch of a quarantined TaskDef: %v", err)
	}
	service.WaitWorkers()
	if err := service.Reap(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	run, err := db.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	return run
}

// TestManualRunOfQuarantinedTask: a manual run (task.run) of a quarantined
// TaskDef is allowed. A failing one keeps the quarantine without reporting it
// again; a successful one clears the streak and Triggers dispatch again.
func TestManualRunOfQuarantinedTask(t *testing.T) {
	db := setupBackoffProject(t)
	fake := backendtest.New(1)
	var clock time.Time
	service := quarantineQuickly(t, db, fake, &clock)

	if run := manualRun(t, db, service, clock); run.State != model.RunFailed {
		t.Fatalf("manual run state = %s, want failed", run.State)
	}
	if st, _ := failureState(t, db); !st.Quarantined() || st.ConsecutiveFailures != 3 {
		t.Fatalf("streak after a failed manual run = %+v, want still quarantined with 3 failures", st)
	}
	if got := eventTypeCount(t, db, "task_quarantined"); got != 1 {
		t.Fatalf("task_quarantined events = %d, want 1 (not reported again)", got)
	}
	if minuteStep(t, db, service, &clock, 300) {
		t.Fatal("a Trigger dispatched the TaskDef while it was quarantined")
	}

	fake.SetExit(0)
	if run := manualRun(t, db, service, clock); run.State != model.RunCompleted {
		t.Fatalf("manual run state = %s, want completed", run.State)
	}
	if st, _ := failureState(t, db); st.ConsecutiveFailures != 0 || st.TaskFailures != 0 || st.Quarantined() {
		t.Fatalf("streak after a successful manual run = %+v, want cleared", st)
	}
	if !minuteStep(t, db, service, &clock, 301) {
		t.Fatal("no Trigger dispatch after a successful manual run cleared the quarantine")
	}
}

// TestTaskDefChangeClearsQuarantine: editing the TaskDef's command lifts the
// quarantine on the next tick — the failing thing has changed — and records a
// task_streak_cleared Event. Changing only its timeout does not.
func TestTaskDefChangeClearsQuarantine(t *testing.T) {
	db := setupBackoffProject(t)
	var clock time.Time
	service := quarantineQuickly(t, db, backendtest.New(1), &clock)

	var registry struct {
		Projects []struct {
			Path string `json:"path"`
		} `json:"projects"`
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".auto", "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &registry); err != nil {
		t.Fatal(err)
	}
	writeTask := func(task string) {
		t.Helper()
		cfg := `{"id":"demo","tasks":{"failing":` + task + `},` +
			`"triggers":{"every-minute":{"type":"cron","when":"* * * * *","tasks":["failing"]}}}`
		if err := os.WriteFile(filepath.Join(registry.Projects[0].Path, ".auto", "watch", "project.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeTask(`{"type":"bash","command":"exit 1","timeout":"30m"}`)
	if minuteStep(t, db, service, &clock, 300) {
		t.Fatal("a timeout-only change lifted the quarantine")
	}
	if got := eventTypeCount(t, db, "task_streak_cleared"); got != 0 {
		t.Fatalf("task_streak_cleared events = %d, want 0", got)
	}

	writeTask(`{"type":"bash","command":"exit 2"}`)
	if !minuteStep(t, db, service, &clock, 301) {
		t.Fatal("no dispatch on the tick after the TaskDef's command changed")
	}
	if got := eventTypeCount(t, db, "task_streak_cleared"); got != 1 {
		t.Fatalf("task_streak_cleared events = %d, want 1", got)
	}
	// The new definition failed once: a fresh streak, not the old one.
	if st, _ := failureState(t, db); st.ConsecutiveFailures != 1 || st.Quarantined() {
		t.Fatalf("streak after the change = %+v, want a fresh streak of 1", st)
	}
}

// TestInfrastructureFailuresBackOffButNeverQuarantine: eight consecutive
// start_failed failures (the Backend cannot start anything) follow the same
// backoff schedule as any failure but never quarantine the TaskDef, because
// the task itself never failed. Once Start works again the TaskDef dispatches
// with no operator action, and its success clears the streak.
func TestInfrastructureFailuresBackOffButNeverQuarantine(t *testing.T) {
	db := setupBackoffProject(t)
	ctx := context.Background()
	fake := backendtest.New(0)
	fake.SetStartErr(errors.New("tmux server is down"))
	var clock time.Time
	service := daemon.New(db, backend.NewRegistry(fake), nil, func() time.Time { return clock }, nil)

	var dispatched []int
	for m := range 191 {
		if minuteStep(t, db, service, &clock, m) {
			dispatched = append(dispatched, m)
		}
	}
	if want := []int{0, 1, 3, 7, 15, 31, 63, 127}; !reflect.DeepEqual(dispatched, want) {
		t.Fatalf("dispatch minutes while Start fails:\n got %v\nwant %v", dispatched, want)
	}
	runs, err := db.ListRunsByStates(ctx, model.RunFailed)
	if err != nil || len(runs) != 8 {
		t.Fatalf("failed runs = %d (%v), want 8", len(runs), err)
	}
	for i := range runs {
		if runs[i].FailureReason != "start_failed" {
			t.Fatalf("run %d failure_reason = %q, want start_failed", runs[i].ID, runs[i].FailureReason)
		}
	}
	st, _ := failureState(t, db)
	if st.ConsecutiveFailures != 8 || st.TaskFailures != 0 || st.Quarantined() {
		t.Fatalf("streak after 8 start failures = %+v, want 8 failures backing off, 0 task failures, not quarantined", st)
	}
	if got := eventTypeCount(t, db, "task_quarantined"); got != 0 {
		t.Fatalf("task_quarantined events = %d, want 0", got)
	}

	// The outage ends. The TaskDef is still inside the 64-minute window that
	// followed the 8th failure, then dispatches by itself and succeeds.
	fake.SetStartErr(nil)
	if minuteStep(t, db, service, &clock, 190) {
		t.Fatal("dispatched inside the backoff window")
	}
	if !minuteStep(t, db, service, &clock, 191) {
		t.Fatal("no dispatch once the backoff window ended and Start works again")
	}
	if st, _ := failureState(t, db); st.ConsecutiveFailures != 0 || st.TaskFailures != 0 || st.Quarantined() {
		t.Fatalf("streak after the recovered run = %+v, want cleared", st)
	}
	if !minuteStep(t, db, service, &clock, 192) {
		t.Fatal("no dispatch on the tick after a successful run")
	}
}

// TestInfrastructureFailuresDoNotCountTowardQuarantine: start failures mixed
// into a run of real failures extend backoff but not the quarantine count, so
// the threshold is reached only by failures of the task itself.
func TestInfrastructureFailuresDoNotCountTowardQuarantine(t *testing.T) {
	db := setupBackoffProject(t)
	fake := backendtest.New(1)
	var clock time.Time
	service := daemon.New(db, backend.NewRegistry(fake), nil, func() time.Time { return clock }, nil)
	service.SetQuarantineAfter(3)

	// Failures at minutes 0, 1, 3, 7, 15: exit_nonzero, then two start_failed,
	// then two more exit_nonzero.
	startFails := map[int]bool{1: true, 3: true}
	for _, m := range []int{0, 1, 3, 7} {
		if startFails[m] {
			fake.SetStartErr(errors.New("tmux server is down"))
		} else {
			fake.SetStartErr(nil)
		}
		if !minuteStep(t, db, service, &clock, m) {
			t.Fatalf("expected a dispatch at minute %d", m)
		}
	}
	if st, _ := failureState(t, db); st.ConsecutiveFailures != 4 || st.TaskFailures != 2 || st.Quarantined() {
		t.Fatalf("streak after 4 failures (2 of the task) = %+v, want not quarantined", st)
	}
	if !minuteStep(t, db, service, &clock, 15) {
		t.Fatal("expected a dispatch at minute 15")
	}
	if st, _ := failureState(t, db); st.ConsecutiveFailures != 5 || st.TaskFailures != 3 || !st.Quarantined() {
		t.Fatalf("streak after the 3rd task failure = %+v, want quarantined", st)
	}
}
