package bus

// Data-plane event types for the auto-watch daemon task lifecycle.
// These are always-on (NOT gated by --ctl-events).
const (
	TypeWatchTaskStarted   = "watch.task.started"
	TypeWatchTaskCompleted = "watch.task.completed"
	TypeWatchTaskFailed    = "watch.task.failed"
	// TypeWatchTaskQuarantined is emitted once, by the failure that tips a
	// TaskDef's consecutive-failure streak into quarantine. It carries the run
	// that tipped it; message names the remediation.
	TypeWatchTaskQuarantined = "watch.task.quarantined"
)

// WatchTaskData is the data-plane task lifecycle payload per §6.5.
type WatchTaskData struct {
	TaskID      string `json:"task_id"`
	RunID       int64  `json:"run_id"`
	TriggerID   string `json:"trigger_id"`
	SessionName string `json:"session_name,omitempty"`
	ResourceKey string `json:"resource_key"`
	Message     string `json:"message,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	// Reason classifies a failed run on watch.task.failed
	// (exit_nonzero | session_lost | timed_out | start_failed | exit_unrecorded |
	// backend_unavailable).
	// It is omitempty, so watch.task.started / watch.task.completed payloads are
	// unchanged.
	Reason string `json:"reason,omitempty"`
}

// RunProvenance carries envelope provenance from a run record, keeping bus
// free of auto-watch/model imports.
type RunProvenance struct {
	Project  string
	Branch   string
	Worktree string
	Remote   string
	Commit   string
}

// NewWatchTask constructs a watch.task.* event with the given type, run
// provenance, and task data payload.
func NewWatchTask(typ string, p RunProvenance, d WatchTaskData) (Event, error) {
	ev, err := NewEvent(typ, "auto/watch/daemon", d)
	if err != nil {
		return Event{}, err
	}
	ev.Project = p.Project
	ev.Branch = p.Branch
	ev.Worktree = p.Worktree
	ev.Remote = p.Remote
	ev.Commit = p.Commit
	return ev, nil
}
