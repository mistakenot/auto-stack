package writer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mistakenot/auto-etl/internal/model"
)

// partitionCase is one read-merge-write site in the git, GitHub or hooks
// writers: the partition it targets, a call that writes one row with the given
// ID into exactly that partition, and a reader returning the IDs stored there.
type partitionCase struct {
	name   string
	source string // the `auto etl run --only` source that owns the partition
	path   func(dir string) string
	write  func(dir, id string) error
	ids    func(path string) ([]string, error)
}

func idsOf[T any](id func(*T) string) func(string) ([]string, error) {
	return func(path string) ([]string, error) {
		rows, err := readExistingParquet[T](path)
		if err != nil {
			return nil, err
		}
		out := make([]string, len(rows))
		for i := range rows {
			out[i] = id(&rows[i])
		}
		return out, nil
	}
}

func monthPath(dataset string) func(string) string {
	return func(dir string) string {
		return filepath.Join(dir, dataset, "year=2026", "month=03", dataset+".parquet")
	}
}

func partitionCases() []partitionCase {
	return []partitionCase{
		{
			name:   "git_repositories",
			source: "git",
			path: func(dir string) string {
				return filepath.Join(dir, "git_repositories", "git_repositories.parquet")
			},
			write: func(dir, id string) error {
				return WriteGit(dir, &model.GitETLResult{Repositories: []model.GitRepository{{RepoID: id}}})
			},
			ids: idsOf(func(r *model.GitRepository) string { return r.RepoID }),
		},
		{
			name:   "git_refs",
			source: "git",
			path: func(dir string) string {
				return filepath.Join(dir, "git_refs", "git_refs.parquet")
			},
			write: func(dir, id string) error {
				return WriteGit(dir, &model.GitETLResult{Refs: []model.GitRef{{ID: id}}})
			},
			ids: idsOf(func(r *model.GitRef) string { return r.ID }),
		},
		{
			name:   "commits",
			source: "git",
			path:   monthPath("commits"),
			write: func(dir, id string) error {
				return WriteGit(dir, &model.GitETLResult{Commits: []model.Commit{{ID: id, Year: 2026, Month: 3}}})
			},
			ids: idsOf(func(r *model.Commit) string { return r.ID }),
		},
		{
			name:   "commit_files",
			source: "git",
			path:   monthPath("commit_files"),
			write: func(dir, id string) error {
				return WriteGit(dir, &model.GitETLResult{Files: []model.CommitFile{{ID: id, Year: 2026, Month: 3}}})
			},
			ids: idsOf(func(r *model.CommitFile) string { return r.ID }),
		},
		{
			name:   "commit_hunks",
			source: "git",
			path:   monthPath("commit_hunks"),
			write: func(dir, id string) error {
				return WriteGit(dir, &model.GitETLResult{Hunks: []model.CommitHunk{{ID: id, Year: 2026, Month: 3}}})
			},
			ids: idsOf(func(r *model.CommitHunk) string { return r.ID }),
		},
		{
			name:   "pull_requests",
			source: "github",
			path:   monthPath("pull_requests"),
			write: func(dir, id string) error {
				return WriteGitHub(dir, &model.GitHubSyncResult{PullRequests: []model.PullRequest{{ID: id, Year: 2026, Month: 3}}})
			},
			ids: idsOf(func(r *model.PullRequest) string { return r.ID }),
		},
		{
			name:   "pull_request_comments",
			source: "github",
			path:   monthPath("pull_request_comments"),
			// Each comment belongs to its own PR: mergeComments replaces every
			// stored comment of a PR it is given, so a shared PRID would make
			// rows disappear by design rather than by a lost write.
			write: func(dir, id string) error {
				return WriteGitHub(dir, &model.GitHubSyncResult{Comments: []model.PRComment{{ID: id, PRID: "pr-" + id, Year: 2026, Month: 3}}})
			},
			ids: idsOf(func(r *model.PRComment) string { return r.ID }),
		},
		{
			name:   "hooks",
			source: "hooks",
			path:   monthPath("hooks"),
			write: func(dir, id string) error {
				return WriteHooks(dir, []model.HookEventRow{{ID: id, Year: 2026, Month: 3}})
			},
			ids: idsOf(func(r *model.HookEventRow) string { return r.ID }),
		},
	}
}

// An unreadable partition must stop the write and stay on disk untouched.
// Writing the incoming rows over it would destroy every row it held, and the
// git, GitHub and hooks cursors advance after a successful write, so those rows
// would never be re-ingested.
func TestWritersRefuseToOverwriteAnUnreadablePartition(t *testing.T) {
	const junk = "this is not parquet"
	for _, tc := range partitionCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.path(dir)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(path, []byte(junk), 0o644); err != nil {
				t.Fatalf("write junk: %v", err)
			}

			err := tc.write(dir, "incoming")
			if err == nil {
				t.Fatal("write succeeded over an unreadable partition; it must fail instead of discarding the stored rows")
			}
			if hint := "auto etl run --full --only " + tc.source; !strings.Contains(err.Error(), hint) {
				t.Errorf("error %q lacks the remediation hint %q", err, hint)
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil || string(data) != junk {
				t.Error("the unreadable partition was modified; it must be left untouched for inspection")
			}
		})
	}
}

// Read-merge-write is only safe under one writer at a time. `auto etl run` is on
// a */10 cron and overlaps manual runs trivially, so concurrent git, GitHub and
// hooks writers into one partition must serialise rather than lose rows.
func TestWritersConcurrentWritesDoNotLoseRows(t *testing.T) {
	const writers = 8
	for _, tc := range partitionCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var wg sync.WaitGroup
			errs := make([]error, writers)
			for i := range writers {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					errs[i] = tc.write(dir, fmt.Sprintf("r%d", i))
				}(i)
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("writer %d: %v", i, err)
				}
			}

			ids, err := tc.ids(tc.path(dir))
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			got := make(map[string]bool, len(ids))
			for _, id := range ids {
				got[id] = true
			}
			for i := range writers {
				if id := fmt.Sprintf("r%d", i); !got[id] {
					t.Errorf("row %q lost to a concurrent write (have %d of %d)", id, len(got), writers)
				}
			}
		})
	}
}
