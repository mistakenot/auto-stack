package doctor

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
)

// checkReadonly reports whether this Host can start readonly runs. used is
// false, and there is nothing to report, when no registered Project has a
// readonly TaskDef. It judges the Host only: whether a Project's checkout is on
// its default branch changes by the minute, and is checked at each start.
func checkReadonly(ctx context.Context) (check model.DoctorCheck, used bool) {
	tasks := readonlyTasks()
	if len(tasks) == 0 {
		return model.DoctorCheck{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	check = model.DoctorCheck{Name: "readonly", Status: "ok", Message: "this Host can start readonly tasks: " + strings.Join(tasks, ", ")}
	if probe := backend.ProbeReadOnly(ctx); !probe.Available {
		check.Status = "fail"
		check.Message = fmt.Sprintf("this Host cannot start readonly tasks (%s): %s", strings.Join(tasks, ", "), probe.Reason)
		check.Remediation = probe.Remediation
	}
	return check, true
}

// readonlyTasks lists the readonly TaskDefs of every registered Project as
// <project>/<task>. A registry or project config that does not load is skipped:
// the daemon runs nothing from it, and other checks report it.
func readonlyTasks() []string {
	path, err := config.ProjectsPath()
	if err != nil {
		return nil
	}
	registry, err := config.LoadGlobalConfig(path)
	if err != nil {
		return nil
	}
	usable, _ := config.UsableGlobalConfig(registry)
	var out []string
	for i := range usable.Projects {
		cfg, err := config.LoadProjectConfig(usable.Projects[i].Path)
		if err != nil {
			continue
		}
		for id, task := range cfg.Tasks {
			if task.Readonly {
				out = append(out, usable.Projects[i].ID+"/"+id)
			}
		}
	}
	sort.Strings(out)
	return out
}
