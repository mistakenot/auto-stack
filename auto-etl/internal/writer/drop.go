package writer

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/mistakenot/auto-etl/internal/model"
)

// DropStats reports what DropAgents removed.
type DropStats struct {
	Sessions   int
	Messages   int
	Partitions int // partition files rewritten or removed
}

// DropAgents removes every Session whose agent is in agents, and every Message
// of those Sessions, from the messages and sessions datasets. Rows of other
// agents are left byte-for-byte as they are in any partition that holds none of
// the dropped rows, and kept in every partition that does.
//
// It is the scoped half of `--full --agent X`: Messages carry no agent column,
// so they are matched through the session_id of the dropped Session rows. The
// Session rows are removed only after every Message partition is done, so the
// operation can be retried after a failure or interruption.
func DropAgents(outputDir string, agents map[string]bool) (DropStats, error) {
	var stats DropStats
	if len(agents) == 0 {
		return stats, nil
	}
	unlock, err := lockOutput(outputDir)
	if err != nil {
		return stats, fmt.Errorf("lock output dir: %w", err)
	}
	defer unlock()

	sessionFiles, err := partitionFiles(filepath.Join(outputDir, "sessions"), "sessions.parquet")
	if err != nil {
		return stats, err
	}
	messageFiles, err := partitionFiles(filepath.Join(outputDir, "messages"), "messages.parquet")
	if err != nil {
		return stats, err
	}

	// Pass 1, read-only: collect the Session ids to drop.
	dropped := map[string]bool{}
	for _, path := range sessionFiles {
		rows, err := readExistingParquet[model.AgentSession](path)
		if err != nil {
			return stats, fmt.Errorf("read %s: %w", path, err)
		}
		for i := range rows {
			if agents[rows[i].Agent] {
				dropped[rows[i].ID] = true
			}
		}
	}
	if len(dropped) == 0 {
		return stats, nil
	}

	// Pass 2: Messages first. The Session rows are the only record of which
	// agent a Message belongs to, so they are removed last: a run that fails or
	// is interrupted here leaves them in place, and a retry finds the same ids.
	for _, path := range messageFiles {
		n, err := filterPartition(path, func(m *model.AgentMessage) bool { return !dropped[m.SessionID] })
		if err != nil {
			return stats, err
		}
		if n > 0 {
			stats.Messages += n
			stats.Partitions++
		}
	}

	// Pass 3: the Session rows.
	for _, path := range sessionFiles {
		n, err := filterPartition(path, func(s *model.AgentSession) bool { return !dropped[s.ID] })
		if err != nil {
			return stats, err
		}
		if n > 0 {
			stats.Sessions += n
			stats.Partitions++
		}
	}
	return stats, nil
}

// filterPartition rewrites one partition keeping only the rows keep accepts,
// and returns how many rows it removed. A partition left empty is deleted; an
// untouched partition is not rewritten.
func filterPartition[T any](path string, keep func(*T) bool) (int, error) {
	rows, err := readExistingParquet[T](path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w (refusing to rewrite it)", path, err)
	}
	kept := rows[:0:0]
	for i := range rows {
		if keep(&rows[i]) {
			kept = append(kept, rows[i])
		}
	}
	removed := len(rows) - len(kept)
	switch {
	case removed == 0:
		return 0, nil
	case len(kept) == 0:
		if err := os.Remove(path); err != nil {
			return 0, fmt.Errorf("remove emptied partition %s: %w", path, err)
		}
	default:
		if err := writeParquet(path, kept); err != nil {
			return 0, fmt.Errorf("rewrite %s: %w", path, err)
		}
	}
	return removed, nil
}

// partitionFiles lists every file named name under dir, sorted. A missing dir
// yields none.
func partitionFiles(dir, name string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == dir && os.IsNotExist(err) {
				return filepath.SkipDir
			}
			return err
		}
		if !d.IsDir() && d.Name() == name {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %s partitions: %w", dir, err)
	}
	sort.Strings(files)
	return files, nil
}
