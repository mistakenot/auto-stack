package runner

import (
	"errors"

	"github.com/mistakenot/auto-watch/internal/model"
)

// errReadonlyUnsupported is why a readonly TaskDef is refused at start.
var errReadonlyUnsupported = errors.New("readonly tasks are not supported yet, so this run was refused rather than started with write access; to run it now in a worktree of its own, remove readonly and writable from the task")

// CheckReadonlySupported refuses a readonly TaskDef. The config fields exist
// but nothing enforces them yet, and running the task in a worktree with write
// access would be misleading. auto-rorv.3 replaces this with the real launch.
func CheckReadonlySupported(task *model.TaskDef) error {
	if task.Readonly {
		return errReadonlyUnsupported
	}
	return nil
}
