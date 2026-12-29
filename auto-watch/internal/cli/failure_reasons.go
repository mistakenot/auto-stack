package cli

// reasonHelp explains one failure_reason: what it means, and what to do next.
type reasonHelp struct {
	Meaning string
	Next    string
}

// failureReasonHelp has an entry for each of daemon.FailureReasons. `auto watch
// docs` prints them all; `run get --text` prints Next for the run at hand.
var failureReasonHelp = map[string]reasonHelp{
	"exit_nonzero": {
		Meaning: "The command or Claude exited with an error.",
		Next:    "Read output_tail, then the file at output_path. For a Claude run, claude-stream.jsonl shows what it did, and startup whether an MCP server failed.",
	},
	"timed_out": {
		Meaning: "Still going at its timeout, so it was stopped.",
		Next:    "For a Claude run, claude-stream.jsonl shows what it was doing. Raise the task's timeout, or give it less to do.",
	},
	"start_failed": {
		Meaning: "It never started: a git, worktree or backend problem. For a readonly task, also when a condition under Read-only tasks is not met.",
		Next:    "error_message says which. Fix that; the task starts again by itself at a later fire.",
	},
	"session_lost": {
		Meaning: "Its session vanished before it finished, e.g. a reboot, a daemon restart or a stopped tmux server.",
		Next:    "Usually nothing: wait for the next fire. If it repeats, look for what stops the session.",
	},
	"exit_unrecorded": {
		Meaning: "It ended, but its exit code could not be read.",
		Next:    "See how far it got at output_path, or in claude-stream.jsonl for a Claude run, and check free disk space.",
	},
	"backend_unavailable": {
		Meaning: "The backend it ran on is not in this version of the daemon, so it could not be watched or stopped.",
		Next:    "Run auto watch doctor to see the backends there are, and close any session left behind by hand.",
	},
	"cancelled": {
		Meaning: "Someone stopped it with auto watch clean --force.",
		Next:    "Nothing. It does not count as a failure of the task.",
	},
}
