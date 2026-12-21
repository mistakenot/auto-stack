package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	sharedconfig "github.com/mistakenot/auto-shared/config"

	gitextract "github.com/mistakenot/auto-etl/internal/git"
	ghclient "github.com/mistakenot/auto-etl/internal/github"
	hooksingest "github.com/mistakenot/auto-etl/internal/hooks"
	"github.com/mistakenot/auto-etl/internal/model"
	"github.com/mistakenot/auto-etl/internal/parser"
	"github.com/mistakenot/auto-etl/internal/progress"
	"github.com/mistakenot/auto-etl/internal/transform"
	"github.com/mistakenot/auto-etl/internal/writer"
	sharedgit "github.com/mistakenot/auto-shared/git"
	sharedhooks "github.com/mistakenot/auto-shared/hooks"
	"github.com/spf13/cobra"
)

var (
	inputDir      string
	codexInputDir string
	agentFlag     []string
	outputDir     string
	fullRun       bool
	onlyFlag      []string
	repoPathFlag  []string
	sinceFlag     string
)

// validOnlyValues is the set of valid --only values.
var validOnlyValues = map[string]bool{
	"sessions": true,
	"github":   true,
	"git":      true,
	"hooks":    true,
}

func newRunCmd() *cobra.Command {
	defaultInput, defaultOutput := homeDefaults()
	defaultCodexInput := codexDefault()

	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Run the ETL pipeline",
		Long: `Run the ETL pipeline: ingest Sessions and the other sources into partitioned parquet.

The sessions source covers every agent:
  claude  every *.jsonl under --input (default ~/.claude/projects)
  codex   rollout-*.jsonl and rollout-*.jsonl.zst under --codex-input/{yyyy}/{mm}/{dd}/
          (default $CODEX_HOME/sessions, else ~/.codex/sessions), plus the sibling
          archived_sessions/ directory. A missing directory is not an error.
          Codex rollouts are discovered and counted but not parsed yet; --debug
          reports them as skipped.

Use --agent to limit the sessions source to some agents (repeatable; default all).
With --full, the sessions source discards and rebuilds only the selected agents'
rows: every agent's rows when --agent is not given.`,
		Example: `  auto etl run                                  # every source, every agent
  auto etl run --only sessions --agent claude   # Claude Sessions only
  auto etl run --only sessions --agent codex --full  # rebuild Codex rows, keep Claude rows`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var runStart time.Time
			if debug {
				runStart = time.Now()
			}

			// Parse and validate --only flag
			sources, err := parseOnlyFlag(onlyFlag)
			if err != nil {
				return err
			}
			agents, err := parseAgentFlag(agentFlag)
			if err != nil {
				return err
			}
			if len(agentFlag) > 0 && !sources["sessions"] {
				return errors.New("--agent limits the sessions source, which --only leaves out; add sessions to --only or drop --agent")
			}

			if fullRun {
				for _, source := range []string{"sessions", "git", "github", "hooks"} {
					if !sources[source] {
						continue
					}
					if source == "sessions" {
						err = resetSessions(outputDir, agents)
					} else {
						err = resetSource(source, outputDir)
					}
					if err != nil {
						return err
					}
				}
			}

			if !sources["sessions"] || agents[parser.AgentClaude] {
				fmt.Printf("input:  %s\n", inputDir)
			}
			if sources["sessions"] && agents[parser.AgentCodex] {
				fmt.Printf("codex input: %s\n", codexInputDir)
			}
			fmt.Printf("output: %s\n", outputDir)

			remotes := loadRemotesCache()
			hostID := loadHostID()

			// Session ETL phase
			if sources["sessions"] {
				if err := runSessionETL(hostID, remotes, sessionSources(agents)); err != nil {
					return err
				}
			}

			// Registry gate: narrow repo discovery (GitHub + git history) to
			// registered projects, matched path-first then remote-fallback. We
			// filter a COPY so the canonical remotes cache is never narrowed
			// (AC-6), and so --repo-path can still flow ungated into runGitETL.
			gated := remotes
			if sources["github"] || sources["git"] {
				reg := loadRegistryQuietly()
				var stats gateStats
				gated, stats = filterRemotesByRegistry(remotes, reg)
				if stats.skipped > 0 || len(reg.Projects) == 0 {
					fmt.Fprintln(os.Stderr, gateSummary(stats, len(reg.Projects) == 0))
				}
			}

			// GitHub PR sync phase
			if sources["github"] {
				explicitGitHub := len(onlyFlag) > 0 && !sources["sessions"]
				if err := runGitHubSync(cmd.Context(), hostID, gated, explicitGitHub); err != nil {
					return err
				}
			}

			// Git history ETL phase
			if sources["git"] {
				if err := runGitETL(hostID, gated, repoPathFlag, sinceFlag); err != nil {
					return err
				}
			}

			// Hooks ETL phase
			if sources["hooks"] {
				if err := runHooksETL(hostID); err != nil {
					return err
				}
			}

			// Persist updated remotes cache
			saveRemotesCache(remotes)

			if debug {
				fmt.Fprintf(os.Stderr, "[debug] total: %s\n", time.Since(runStart))
			}
			fmt.Println("done")
			return nil
		},
	}

	runCmd.Flags().StringVar(&inputDir, "input", defaultInput, "Input directory containing raw session data")
	runCmd.Flags().StringVar(&codexInputDir, "codex-input", defaultCodexInput,
		"Codex sessions directory holding {yyyy}/{mm}/{dd}/rollout-*.jsonl; its sibling archived_sessions/ is read too. A missing directory is not an error.")
	runCmd.Flags().StringSliceVar(&agentFlag, "agent", nil,
		"Limit the sessions source to these agents (repeatable: claude, codex). Default: all.")
	runCmd.Flags().StringVar(&outputDir, "output", defaultOutput, "Output directory for transformed parquet files")
	runCmd.Flags().BoolVar(&fullRun, "full", false,
		"Discard the derived output and ingestion cursor for the selected sources, then rebuild them from source. "+
			"Ordinary runs are already additive and self-healing; use this only to drop rows whose sources are gone.")
	runCmd.Flags().StringSliceVar(&onlyFlag, "only", nil, "Run only specified ETL sources (sessions, github, git, hooks). Default: all.")
	runCmd.Flags().StringSliceVar(&repoPathFlag, "repo-path", nil, "Explicit git repo paths to index (for --only git)")
	runCmd.Flags().StringVar(&sinceFlag, "since", "", "Limit initial git history depth (e.g. 5m, 2h, 5d, 3w, 6mo, 1y)")

	return runCmd
}

// parseOnlyFlag validates and normalizes the --only flag values.
// Returns a set of sources to run. If no flag provided, all sources are enabled.
func parseOnlyFlag(values []string) (map[string]bool, error) {
	if len(values) == 0 {
		// Default: run all
		return map[string]bool{"sessions": true, "github": true, "git": true, "hooks": true}, nil
	}

	sources := make(map[string]bool)
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		if !validOnlyValues[v] {
			valid := make([]string, 0, len(validOnlyValues))
			for k := range validOnlyValues {
				valid = append(valid, k)
			}
			return nil, fmt.Errorf("invalid --only value %q; valid values: %s", v, strings.Join(valid, ", "))
		}
		sources[v] = true
	}
	return sources, nil
}

// validAgents is the set of valid --agent values, in display order.
var validAgents = parser.Agents()

// parseAgentFlag validates and normalizes the --agent flag values (trimmed,
// lowercased, deduplicated). Returns the set of agents the sessions source
// covers; no values means every agent.
func parseAgentFlag(values []string) (map[string]bool, error) {
	agents := make(map[string]bool, len(validAgents))
	if len(values) == 0 {
		for _, a := range validAgents {
			agents[a] = true
		}
		return agents, nil
	}
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(v))
		if !slices.Contains(validAgents, v) {
			return nil, fmt.Errorf("invalid --agent value %q; valid values: %s", v, strings.Join(validAgents, ", "))
		}
		agents[v] = true
	}
	return agents, nil
}

// sessionSources builds the sessions source's per-agent inputs for the selected
// agents, in parser.Agents() order.
func sessionSources(agents map[string]bool) []parser.Source {
	var sources []parser.Source
	for _, a := range validAgents {
		if !agents[a] {
			continue
		}
		switch a {
		case parser.AgentClaude:
			sources = append(sources, parser.ClaudeSource(inputDir))
		case parser.AgentCodex:
			sources = append(sources, parser.CodexSource(codexInputDir))
		}
	}
	return sources
}

func runSessionETL(hostID string, remotes map[string]string, sources []parser.Source) error {
	var phaseStart time.Time

	// Parse phase
	if debug {
		phaseStart = time.Now()
	}
	parseBar := &progress.Bar{Label: "parsing"}
	sessions, scanStats, err := parser.ScanSources(sources, func(current, total int) {
		parseBar.Total = total
		parseBar.Update(current)
	})
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	parseBar.Done()
	fmt.Printf("parsed %d sessions\n", len(sessions))
	reportSkipped(sources, scanStats)
	if debug {
		for _, src := range sources {
			st := scanStats[src.Agent]
			fmt.Fprintf(os.Stderr, "[debug] %s: %d files found in %s, %d parsed, %d failed, %d empty",
				src.Agent, st.Found, src.Root, st.Parsed, st.Failed, st.Empty)
			if st.NoParser > 0 {
				fmt.Fprintf(os.Stderr, ", %d skipped: no %s parser yet", st.NoParser, src.Agent)
			}
			fmt.Fprintln(os.Stderr)
		}
		fmt.Fprintf(os.Stderr, "[debug] parse: %s\n", time.Since(phaseStart))
	}

	// Transform phase
	var remotesMu sync.Mutex
	cfg := transform.DefaultConfig()
	cfg.HostID = hostID
	cfg.GitRemoteForSession = func(workspace string) string {
		remotesMu.Lock()
		defer remotesMu.Unlock()
		return resolveGitRemote(workspace, remotes)
	}

	if debug {
		phaseStart = time.Now()
	}
	transformBar := &progress.Bar{Label: "transforming", Total: len(sessions)}
	rows, err := transform.Transform(sessions, cfg, func(current, total int) {
		transformBar.Update(current)
	})
	if err != nil {
		return fmt.Errorf("transform: %w", err)
	}
	transformBar.Done()
	fmt.Printf("transformed: %d messages, %d sessions\n",
		len(rows.Messages), len(rows.Sessions))
	if debug {
		fmt.Fprintf(os.Stderr, "[debug] transform: %s\n", time.Since(phaseStart))
	}

	// Write phase
	if debug {
		phaseStart = time.Now()
	}
	if err := writer.Write(outputDir, rows); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if debug {
		fmt.Fprintf(os.Stderr, "[debug] write: %s\n", time.Since(phaseStart))
	}

	return nil
}

// reportSkipped prints every file the parser skipped and every file that lost
// malformed lines, on stderr, so no Session data is dropped without a trace.
func reportSkipped(sources []parser.Source, stats parser.ScanStats) {
	for _, src := range sources {
		st := stats[src.Agent]
		if st == nil {
			continue
		}
		for _, f := range st.SkippedFiles {
			fmt.Fprintf(os.Stderr, "warning: skipped %s Session file %s: %s\n", src.Agent, f.Path, f.Reason)
		}
		if n := st.TotalSkippedLines(); n > 0 {
			fmt.Fprintf(os.Stderr, "warning: skipped %d malformed lines in %d %s Session files:\n", n, len(st.SkippedLines), src.Agent)
			for _, l := range st.SkippedLines {
				fmt.Fprintf(os.Stderr, "  %s: %d lines\n", l.Path, l.Lines)
			}
		}
	}
}

func runGitHubSync(ctx context.Context, hostID string, remotes map[string]string, explicitOnly bool) error {
	var phaseStart time.Time

	// Resolve token
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		var err error
		token, err = ghclient.ResolveToken()
		if err != nil {
			if explicitOnly {
				return fmt.Errorf("GitHub auth failed: %w (set GITHUB_TOKEN or run 'gh auth login')", err)
			}
			fmt.Fprintf(os.Stderr, "warning: GitHub auth not available (%v), skipping GitHub sync\n", err)
			return nil
		}
	}

	// Discover repos from remotes cache
	repos := ghclient.DiscoverRepos(remotes)
	if len(repos) == 0 {
		if explicitOnly {
			return errors.New("no GitHub repos found in settings cache — register projects with 'auto init --project' in each repo you want indexed")
		}
		return nil
	}

	client := ghclient.NewRealClient(token)
	fetchCfg := ghclient.FetchConfig{
		HostID:        hostID,
		SyncStatePath: ghclient.SyncStatePath(),
		// The write happens inside FetchAll, before it saves the sync state, so
		// a failed write leaves the cursor where it was.
		Write: func(result *model.GitHubSyncResult) error {
			writeStart := time.Now()
			if err := writer.WriteGitHub(outputDir, result); err != nil {
				return fmt.Errorf("write github: %w", err)
			}
			if debug {
				fmt.Fprintf(os.Stderr, "[debug] github write: %s\n", time.Since(writeStart))
			}
			return nil
		},
	}

	if ctx == nil {
		ctx = context.Background()
	}

	if debug {
		phaseStart = time.Now()
	}
	_, summary, err := ghclient.FetchAll(ctx, client, repos, fetchCfg)
	if err != nil {
		return fmt.Errorf("github sync: %w", err)
	}
	if debug {
		fmt.Fprintf(os.Stderr, "[debug] github fetch+write: %s\n", time.Since(phaseStart))
	}

	// Print summary
	fmt.Fprintf(os.Stderr, "GitHub PR sync complete: %d repos, %d PRs synced", summary.ReposProcessed, summary.PRsSynced)
	if len(summary.Warnings) > 0 {
		fmt.Fprintf(os.Stderr, ", %d warnings:\n", len(summary.Warnings))
		for _, w := range summary.Warnings {
			if w.PR > 0 {
				fmt.Fprintf(os.Stderr, "  - %s#%d: %s\n", w.Repo, w.PR, w.Message)
			} else {
				fmt.Fprintf(os.Stderr, "  - %s: %s\n", w.Repo, w.Message)
			}
		}
	} else {
		fmt.Fprintf(os.Stderr, "\n")
	}

	return nil
}

// --- host ID ---

func loadHostID() string {
	hostPath, err := sharedconfig.HostConfigPath()
	if err != nil {
		hostname, _ := os.Hostname()
		if hostname == "" {
			return "unknown"
		}
		return hostname
	}

	cfg, err := sharedconfig.LoadHost(hostPath)
	if err == nil {
		return cfg.HostID
	}

	// Fallback to hostname
	hostname, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	fmt.Fprintf(os.Stderr, "warning: %s missing valid hostId, using hostname %q\n", hostPath, hostname)
	return hostname
}

// --- git remote cache ---

type etlSettings struct {
	Remotes map[string]string `json:"remotes"`
}

func etlSettingsPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".auto", "etl", "settings.json")
}

func loadRemotesCache() map[string]string {
	data, err := os.ReadFile(etlSettingsPath())
	if err != nil {
		return make(map[string]string)
	}
	var settings etlSettings
	if json.Unmarshal(data, &settings) != nil || settings.Remotes == nil {
		return make(map[string]string)
	}
	return settings.Remotes
}

func saveRemotesCache(remotes map[string]string) {
	if len(remotes) == 0 {
		return
	}
	settings := etlSettings{Remotes: remotes}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return
	}
	path := etlSettingsPath()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	_ = os.WriteFile(path, data, 0o644)
}

func resolveGitRemote(workspace string, cache map[string]string) string {
	if workspace == "" {
		return ""
	}

	// Check cache (empty string is a valid cached result)
	if val, ok := cache[workspace]; ok {
		return val
	}

	// Try to resolve
	remote := gitRemoteOrigin(workspace)
	cache[workspace] = remote
	return remote
}

func gitRemoteOrigin(dir string) string {
	cmd := exec.Command("git", "-C", dir, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func runGitETL(hostID string, remotes map[string]string, explicitPaths []string, since string) error {
	var phaseStart time.Time
	if debug {
		phaseStart = time.Now()
	}

	etlRunID := fmt.Sprintf("git-%d", time.Now().UnixMilli())
	collectedAt := time.Now().UnixMilli()

	statePath := gitextract.GitSyncStatePath()
	syncState := gitextract.LoadGitSyncState(statePath)

	repos := gitextract.DiscoverRepos(remotes, explicitPaths)
	if len(repos) == 0 {
		fmt.Fprintf(os.Stderr, "git ETL: no repos found\n")
		return nil
	}

	fmt.Fprintf(os.Stderr, "git ETL: discovered %d repo(s)\n", len(repos))

	var totalCommits, totalFiles, totalHunks int

	for _, repo := range repos {
		normalized := sharedgit.NormalizeRemoteURL(repo.Remote)
		var repoID string
		if normalized != "" {
			repoID = sharedgit.ComputeRepoID(normalized)
		} else {
			repoID = sharedgit.ComputeRepoIDFromPath(repo.Path)
		}

		repoState := syncState.GetRepo(repoID)
		config := gitextract.ExtractConfig{
			HostID:      hostID,
			ETLRunID:    etlRunID,
			CollectedAt: collectedAt,
			Since:       since,
			SeenSHAs:    repoState.SeenSHAs,
		}

		result, err := gitextract.ExtractRepo(repo, config)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: git ETL failed for %s: %v\n", repo.Path, err)
			continue
		}

		messagesDir := filepath.Join(outputDir, "messages")
		if err := gitextract.LinkSessionIDs(result.Commits, messagesDir, normalized); err != nil {
			fmt.Fprintf(os.Stderr, "warning: session link fallback: %v\n", err)
		}

		if err := writer.WriteGit(outputDir, result); err != nil {
			return fmt.Errorf("write git %s: %w", repo.Path, err)
		}

		var newSHAs []string
		for i := range result.Commits {
			sha := strings.TrimPrefix(result.Commits[i].ID, repoID+"-")
			newSHAs = append(newSHAs, sha)
		}
		repoState.MarkSeen(newSHAs)

		totalCommits += len(result.Commits)
		totalFiles += len(result.Files)
		totalHunks += len(result.Hunks)

		fmt.Fprintf(os.Stderr, "  %s: %d commits, %d files, %d hunks\n",
			repo.Path, len(result.Commits), len(result.Files), len(result.Hunks))
	}

	if err := syncState.Save(statePath); err != nil {
		return fmt.Errorf("save git sync state: %w", err)
	}

	fmt.Fprintf(os.Stderr, "git ETL complete: %d commits, %d files, %d hunks\n",
		totalCommits, totalFiles, totalHunks)

	if debug {
		fmt.Fprintf(os.Stderr, "[debug] git ETL: %s\n", time.Since(phaseStart))
	}

	return nil
}

func runHooksETL(hostID string) error {
	var phaseStart time.Time
	if debug {
		phaseStart = time.Now()
	}

	statePath := hooksingest.HooksSyncStatePath()
	state := hooksingest.LoadHooksSyncState(statePath)

	rawDir, err := sharedhooks.RawDir()
	if err != nil {
		return fmt.Errorf("hooks raw dir: %w", err)
	}

	rows, err := hooksingest.Ingest(rawDir, state, hostID)
	if err != nil {
		return fmt.Errorf("hooks ingest: %w", err)
	}

	if len(rows) > 0 {
		if err := writer.WriteHooks(outputDir, rows); err != nil {
			return fmt.Errorf("write hooks: %w", err)
		}
	}

	if err := state.Save(statePath); err != nil {
		return fmt.Errorf("save hooks sync state: %w", err)
	}

	fmt.Fprintf(os.Stderr, "hooks ETL: %d events ingested\n", len(rows))
	if debug {
		fmt.Fprintf(os.Stderr, "[debug] hooks ETL: %s\n", time.Since(phaseStart))
	}
	return nil
}

// sourceDatasets maps each ETL source to the output datasets it owns. A --full
// rebuild must delete exactly these for the sources it is rebuilding, and
// nothing else.
var sourceDatasets = map[string][]string{
	"sessions": {"messages", "sessions"},
	"git":      {"commits", "commit_files", "commit_hunks", "git_refs", "git_repositories"},
	"github":   {"pull_requests", "pull_request_comments"},
	"hooks":    {"hooks"},
}

// sourceCursor returns the path of the incremental cursor a source reads to
// decide what it has already ingested, or "" for a source that has none.
//
// Deleting a source's output without also resetting its cursor is unrecoverable:
// the source skips everything it has already seen, so the rows are gone and no
// subsequent run can rebuild them. Sessions has no cursor — it re-derives its
// whole output from the raw corpus every run. Its --full goes through
// resetSessions, which is scoped by agent.
func sourceCursor(source string) string {
	switch source {
	case "git":
		return gitextract.GitSyncStatePath()
	case "github":
		return ghclient.SyncStatePath()
	case "hooks":
		return hooksingest.HooksSyncStatePath()
	default:
		return ""
	}
}

// resetSessions is --full for the sessions source. With every agent selected it
// discards the messages and sessions datasets whole, as resetSource does. With
// --agent narrowing the run it drops only the selected agents' rows, because the
// run that follows rebuilds only those agents: deleting the datasets would lose
// the other agents' rows until their next run, and for good if their raw files
// are gone.
//
// When the sessions source gains a per-file input cursor (auto-6t1.2), its
// entries are keyed by (agent, path), and this is where the selected agents'
// entries are reset.
func resetSessions(outputDir string, agents map[string]bool) error {
	if len(agents) == len(validAgents) {
		return resetSource("sessions", outputDir)
	}
	selected := make([]string, 0, len(agents))
	for _, a := range validAgents {
		if agents[a] {
			selected = append(selected, a)
		}
	}
	stats, err := writer.DropAgents(outputDir, agents)
	if err != nil {
		return fmt.Errorf("full rebuild of %s Sessions: %w", strings.Join(selected, ", "), err)
	}
	fmt.Printf("full rebuild: dropped %d %s sessions and %d messages from %s\n",
		stats.Sessions, strings.Join(selected, ", "), stats.Messages, outputDir)
	return nil
}

// resetSource discards a source's derived output and its ingestion cursor so the
// next run rebuilds it from scratch.
//
// This is scoped per source on purpose. --full used to remove the entire output
// root before --only was consulted, so `--full --only sessions` deleted the git,
// github and hooks datasets too — and because it reset only the git cursor, the
// github and hooks data could never be rebuilt.
func resetSource(source, outputDir string) error {
	for _, dataset := range sourceDatasets[source] {
		path := filepath.Join(outputDir, dataset)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		fmt.Printf("full rebuild: removing %s\n", path)
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	cursor := sourceCursor(source)
	if cursor == "" {
		return nil
	}
	if err := os.Remove(cursor); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reset %s cursor %s: %w", source, cursor, err)
	}
	fmt.Printf("full rebuild: reset %s cursor %s\n", source, cursor)
	return nil
}
