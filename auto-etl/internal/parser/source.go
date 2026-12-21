package parser

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// Agent names, as written to the sessions dataset's `agent` column.
const (
	AgentClaude = "claude"
	AgentCodex  = "codex"
)

// Agents lists every agent the sessions source can ingest, in the order their
// files are discovered and parsed.
func Agents() []string { return []string{AgentClaude, AgentCodex} }

// SourceFile is one raw Session file found by discovery, tagged with the agent
// that wrote it.
//
// Discovery and parsing are separate steps on purpose: a per-file ingestion
// cursor (auto-6t1.2) sits between them, keyed by (Agent, Path), and drops the
// files it has already seen before any of them is opened.
type SourceFile struct {
	Agent string
	Path  string
}

// Source is one agent's ingestion seam: where its Sessions live, how to find
// its files under that root, and how to turn one file into a ParsedSession.
type Source struct {
	Agent string
	Root  string
	// Discover lists the agent's Session files under Root. A missing Root is
	// not an error: it yields no files.
	Discover func(root string) ([]SourceFile, error)
	// Parse turns one discovered file into a ParsedSession. Nil means the agent
	// is discovered but not parsed yet: its files are counted and skipped.
	Parse func(path string) (*ParsedSession, error)
}

// ClaudeSource is the Claude Code source: every *.jsonl under root, which is
// normally ~/.claude/projects.
func ClaudeSource(root string) Source {
	return Source{Agent: AgentClaude, Root: root, Discover: discoverClaude, Parse: ParseSession}
}

// CodexSource is the Codex source: rollout files under root, which is normally
// ~/.codex/sessions, plus the sibling archived_sessions/ directory. It has no
// parser yet (auto-cb5.3), so its files are found, counted and skipped.
func CodexSource(root string) Source {
	return Source{Agent: AgentCodex, Root: root, Discover: discoverCodex}
}

// AgentStats counts what one agent's files did during a scan.
type AgentStats struct {
	Found    int // files discovery returned
	Parsed   int // files that produced a Session
	Failed   int // files the parser could not read
	Empty    int // files that parsed to no lines
	NoParser int // files skipped because the agent has no parser yet

	// SkippedFiles lists every file the parser could not read, with why.
	// Nothing is skipped silently: the run summary prints these, and
	// auto etl doctor reports them as files skipped by the parser.
	SkippedFiles []SkippedFile
	// SkippedLines lists every parsed file that had lines left out because
	// they were not valid JSON, with how many.
	SkippedLines []SkippedLines
}

// SkippedFile is one Session file the parser could not read.
type SkippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// SkippedLines is one Session file that parsed with some lines left out.
type SkippedLines struct {
	Path  string `json:"path"`
	Lines int    `json:"lines"`
}

// TotalSkippedLines sums SkippedLines over every file.
func (a *AgentStats) TotalSkippedLines() int {
	n := 0
	for _, s := range a.SkippedLines {
		n += s.Lines
	}
	return n
}

// ScanStats holds per-agent counts for one scan, keyed by agent.
type ScanStats map[string]*AgentStats

func (s ScanStats) agent(name string) *AgentStats {
	if s[name] == nil {
		s[name] = &AgentStats{}
	}
	return s[name]
}

// Discover runs every source's discovery step and returns the files in source
// order. A failing source stops the scan: a silently partial file list would
// look like Sessions that vanished.
func Discover(sources []Source) ([]SourceFile, error) {
	var files []SourceFile
	for _, src := range sources {
		found, err := src.Discover(src.Root)
		if err != nil {
			return nil, fmt.Errorf("discover %s Sessions in %s: %w", src.Agent, src.Root, err)
		}
		files = append(files, found...)
	}
	return files, nil
}

// ParseFiles parses discovered files with their source's parser. Unparseable
// and empty files are skipped, as are files of an agent with no parser; an
// unparseable file is recorded with its reason in the agent's SkippedFiles. An
// optional progress callback is invoked after each file.
func ParseFiles(sources []Source, files []SourceFile, onProgress ...ProgressFunc) ([]ParsedSession, ScanStats) {
	var progress ProgressFunc
	if len(onProgress) > 0 {
		progress = onProgress[0]
	}
	parsers := make(map[string]func(string) (*ParsedSession, error), len(sources))
	for _, src := range sources {
		parsers[src.Agent] = src.Parse
	}

	stats := ScanStats{}
	for _, src := range sources {
		stats.agent(src.Agent)
	}
	total := len(files)
	var sessions []ParsedSession
	for i, f := range files {
		st := stats.agent(f.Agent)
		st.Found++
		parse := parsers[f.Agent]
		switch s, err := parseOne(parse, f.Path); {
		case parse == nil:
			st.NoParser++
		case err != nil:
			st.Failed++
			st.SkippedFiles = append(st.SkippedFiles, SkippedFile{Path: f.Path, Reason: err.Error()})
		case len(s.Lines) == 0:
			st.Empty++
			st.recordSkippedLines(f.Path, s.SkippedLines)
		default:
			st.recordSkippedLines(f.Path, s.SkippedLines)
			s.Agent = f.Agent
			sessions = append(sessions, *s)
			st.Parsed++
		}
		if progress != nil {
			progress(i+1, total)
		}
	}
	return sessions, stats
}

// recordSkippedLines notes a file's malformed lines, whether or not any
// valid line survived.
func (a *AgentStats) recordSkippedLines(path string, n int) {
	if n > 0 {
		a.SkippedLines = append(a.SkippedLines, SkippedLines{Path: path, Lines: n})
	}
}

func parseOne(parse func(string) (*ParsedSession, error), path string) (*ParsedSession, error) {
	if parse == nil {
		return nil, nil
	}
	return parse(path)
}

// ScanSources discovers and parses every source's files.
func ScanSources(sources []Source, onProgress ...ProgressFunc) ([]ParsedSession, ScanStats, error) {
	files, err := Discover(sources)
	if err != nil {
		return nil, nil, err
	}
	sessions, stats := ParseFiles(sources, files, onProgress...)
	return sessions, stats, nil
}

// --- Claude discovery ---

// discoverClaude lists every *.jsonl under root, skipping Codex rollout files
// so that a Codex tree under the Claude root is never parsed as Claude.
func discoverClaude(root string) ([]SourceFile, error) {
	paths, err := findJSONLFiles(root)
	if err != nil {
		return nil, err
	}
	files := make([]SourceFile, 0, len(paths))
	for _, p := range paths {
		if isRolloutName(filepath.Base(p)) {
			continue
		}
		files = append(files, SourceFile{Agent: AgentClaude, Path: p})
	}
	return files, nil
}

// --- Codex discovery ---

// rolloutName matches a Codex rollout file name, plain or zstd-compressed. The
// thread id follows the local-time timestamp; see
// docs/reference/codex-home-reference.md, "Location and naming".
var rolloutName = regexp.MustCompile(`^rollout-(\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2})-(.+)\.jsonl(\.zst)?$`)

var (
	yearDir  = regexp.MustCompile(`^\d{4}$`)
	monthDir = regexp.MustCompile(`^\d{2}$`)
)

func isRolloutName(name string) bool { return rolloutName.MatchString(name) }

// rolloutThread returns the thread id a rollout file name encodes.
func rolloutThread(name string) string {
	m := rolloutName.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	return m[2]
}

// codexArchiveDir is where Codex moves archived rollouts: a sibling of the
// sessions root.
func codexArchiveDir(root string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(root)), "archived_sessions")
}

// discoverCodex lists Codex rollouts: {root}/{yyyy}/{mm}/{dd}/rollout-*.jsonl
// and .jsonl.zst, plus any rollout under the sibling archived_sessions/.
//
// Each thread is returned once. Codex compresses a rollout in place and moves
// it to archived_sessions/ on archive, so one thread can briefly exist as more
// than one file. The live copy wins over the archived one, and the plain
// .jsonl over the .zst, since a compressed or archived file is a copy of a
// rollout that was complete when it was copied.
func discoverCodex(root string) ([]SourceFile, error) {
	type candidate struct {
		path string
		rank int // lower wins
	}
	best := map[string]candidate{}
	consider := func(path string, archived bool) {
		name := filepath.Base(path)
		thread := rolloutThread(name)
		if thread == "" {
			return
		}
		rank := 0
		if archived {
			rank += 2
		}
		if strings.HasSuffix(name, ".zst") {
			rank++
		}
		if cur, ok := best[thread]; !ok || rank < cur.rank || (rank == cur.rank && path < cur.path) {
			best[thread] = candidate{path: path, rank: rank}
		}
	}

	if err := walkCodexSessions(root, func(p string) { consider(p, false) }); err != nil {
		return nil, err
	}
	if err := walkRollouts(codexArchiveDir(root), func(p string) { consider(p, true) }); err != nil {
		return nil, err
	}

	files := make([]SourceFile, 0, len(best))
	for _, c := range best {
		files = append(files, SourceFile{Agent: AgentCodex, Path: c.path})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// walkCodexSessions visits rollouts at exactly {root}/{yyyy}/{mm}/{dd}/. Any
// other shape — a Claude project tree, a stray file — is ignored.
func walkCodexSessions(root string, visit func(string)) error {
	years, err := readDirIfExists(root)
	if err != nil {
		return err
	}
	for _, y := range years {
		if !y.IsDir() || !yearDir.MatchString(y.Name()) {
			continue
		}
		yPath := filepath.Join(root, y.Name())
		months, err := readDirIfExists(yPath)
		if err != nil {
			return err
		}
		for _, m := range months {
			if !m.IsDir() || !monthDir.MatchString(m.Name()) {
				continue
			}
			mPath := filepath.Join(yPath, m.Name())
			days, err := readDirIfExists(mPath)
			if err != nil {
				return err
			}
			for _, d := range days {
				if !d.IsDir() || !monthDir.MatchString(d.Name()) {
					continue
				}
				dPath := filepath.Join(mPath, d.Name())
				entries, err := readDirIfExists(dPath)
				if err != nil {
					return err
				}
				for _, e := range entries {
					if e.Type().IsRegular() && isRolloutName(e.Name()) {
						visit(filepath.Join(dPath, e.Name()))
					}
				}
			}
		}
	}
	return nil
}

// walkRollouts visits every rollout file under dir at any depth. A missing dir
// is not an error: archived_sessions/ is absent until something is archived.
func walkRollouts(dir string, visit func(string)) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable entries, as Claude discovery does
		}
		if d.Type().IsRegular() && isRolloutName(d.Name()) {
			visit(path)
		}
		return nil
	})
}

// readDirIfExists lists dir, treating a missing or unreadable dir as empty.
func readDirIfExists(dir string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}
