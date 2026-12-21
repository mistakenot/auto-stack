package commands

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/datadyne-io/autodoc/internal/doctree"
	"github.com/datadyne-io/autodoc/internal/frontmatter"
	"github.com/datadyne-io/autodoc/internal/linkcheck"
	"github.com/datadyne-io/autodoc/internal/linkscan"
)

// FixResult holds the collected issues from a fix scan.
type FixResult struct {
	// RootDir is the repo root the scan ran in; link paths are made
	// repo-relative against it.
	RootDir      string
	DocIssues    []docIssue
	LinkIssues   []linkcheck.LinkIssue
	MalformedCnt int
	// FolderSuggestions are advisory: folders whose inline tags could collapse
	// into one .autodoc folder link file. They never fail `fix`.
	FolderSuggestions []FolderLinkSuggestion
	// Damaged are non-Markdown files carrying the front matter block an
	// older `auto doc fixed` wrote into them (auto-6aon).
	Damaged []DamagedFile
}

// HasIssues reports whether the scan found anything that fails `fix`.
// Folder link suggestions are advisory and never count.
func (r *FixResult) HasIssues() bool {
	return len(r.Damaged) > 0 || len(r.DocIssues) > 0 || len(r.LinkIssues) > 0
}

// FixCollect scans for all doc and link issues without producing output.
// It assigns missing doc ids first, so links to new docs can be checked.
func FixCollect(rootDir string, docsDir string, ignores []string) (*FixResult, error) {
	entries, err := doctree.WalkRepo(rootDir, docsDir, ignores...)
	if err != nil {
		return nil, fmt.Errorf("walking docs: %w", err)
	}

	docIssues := collectDocIssues(entries)

	if _, err := writeMissingDocIDs(entries); err != nil {
		return nil, fmt.Errorf("writing missing doc ids: %w", err)
	}

	entries, err = doctree.WalkRepo(rootDir, docsDir, ignores...)
	if err != nil {
		return nil, fmt.Errorf("re-walking docs after id assignment: %w", err)
	}

	links, err := CollectLinkIssues(rootDir, entries)
	if err != nil {
		return nil, err
	}

	damaged, err := findDamagedFiles(rootDir)
	if err != nil {
		return nil, fmt.Errorf("checking for damaged files: %w", err)
	}

	return &FixResult{
		RootDir:           rootDir,
		Damaged:           damaged,
		DocIssues:         docIssues,
		LinkIssues:        links.Issues,
		MalformedCnt:      links.MalformedCnt,
		FolderSuggestions: suggestFolderLinks(rootDir, links.Tags),
	}, nil
}

// LinkScan is the result of checking every code-doc link in a repo.
type LinkScan struct {
	Tags         []linkscan.Tag
	Issues       []linkcheck.LinkIssue
	MalformedCnt int
}

// CollectLinkIssues scans source files, .autodoc files and Markdown docs for
// autodoc tags and checks each against entries. It writes nothing, so `stale`
// can share it with `fix`.
func CollectLinkIssues(rootDir string, entries []doctree.Entry) (*LinkScan, error) {
	scanResult, err := linkscan.ScanFiles(rootDir)
	if err != nil {
		return nil, fmt.Errorf("scanning source tags: %w", err)
	}
	markdownScan, err := linkscan.ScanMarkdownDocs(entries)
	if err != nil {
		return nil, fmt.Errorf("scanning markdown tags: %w", err)
	}
	scanResult.Tags = append(scanResult.Tags, markdownScan.Tags...)
	scanResult.Malformed = append(scanResult.Malformed, markdownScan.Malformed...)

	linkIssues, err := linkcheck.Check(scanResult.Tags, entries)
	if err != nil {
		return nil, fmt.Errorf("checking source links: %w", err)
	}
	linkIssues = append(linkIssues, linkcheck.IssuesFromMalformed(scanResult.Malformed)...)
	sort.Slice(linkIssues, func(i, j int) bool {
		if linkIssues[i].Tag.FilePath != linkIssues[j].Tag.FilePath {
			return linkIssues[i].Tag.FilePath < linkIssues[j].Tag.FilePath
		}
		if linkIssues[i].Tag.Line != linkIssues[j].Tag.Line {
			return linkIssues[i].Tag.Line < linkIssues[j].Tag.Line
		}
		return linkIssues[i].Status < linkIssues[j].Status
	})
	return &LinkScan{Tags: scanResult.Tags, Issues: linkIssues, MalformedCnt: len(scanResult.Malformed)}, nil
}

// Fix writes one self-contained line per issue (location plus action) for an
// AI agent, grouped so each linked doc is reviewed once, followed by a short
// footer with counts and the workflow. It returns an error when issues exist.
func Fix(w io.Writer, rootDir string, docsDir string, parallelism int, agentFiles []string, ignores []string) error {
	result, err := FixCollect(rootDir, docsDir, ignores)
	if err != nil {
		return err
	}
	WriteFixText(w, result, parallelism)
	return result.Err()
}

// Err returns the "found issues" error for a result with issues, else nil.
func (r *FixResult) Err() error {
	if !r.HasIssues() {
		return nil
	}
	return errors.New("found issues: " + r.countsLine() + "; follow each entry's action, then rerun: auto doc fix")
}

type docIssue struct {
	RepoRelPath   string
	MissingFM     bool
	StaleHash     bool
	DefaultTitle  bool
	EmptySummary  bool
	EmptyReadWhen bool
}

func collectDocIssues(entries []doctree.Entry) []docIssue {
	issues := make([]docIssue, 0)

	for i := range entries {
		e := &entries[i]
		repoRelPath := entryDisplayPath(e)
		iss := docIssue{RepoRelPath: repoRelPath}

		if e.Title == "" && e.Summary == "" && e.Hash == "" {
			iss.MissingFM = true
		}

		if !iss.MissingFM {
			expected := frontmatter.ComputeHash(&frontmatter.Doc{
				Title:   e.Title,
				Summary: e.Summary,
				Body:    e.Body,
			})
			if e.Hash != expected {
				iss.StaleHash = true
			}
		}

		base := strings.TrimSuffix(path.Base(repoRelPath), ".md")
		if e.Title == base || e.Title == "" {
			iss.DefaultTitle = true
		}
		if e.Summary == "" && !iss.MissingFM {
			iss.EmptySummary = true
		}
		if e.ReadWhen == "" && !iss.MissingFM {
			iss.EmptyReadWhen = true
		}

		if iss.MissingFM || iss.StaleHash || iss.DefaultTitle || iss.EmptySummary || iss.EmptyReadWhen {
			issues = append(issues, iss)
		}
	}

	return issues
}

func writeMissingDocIDs(entries []doctree.Entry) (int, error) {
	knownIDs := make(map[string]bool, len(entries))
	for i := range entries {
		if entries[i].Id != "" {
			knownIDs[entries[i].Id] = true
		}
	}

	updated := 0
	for i := range entries {
		e := &entries[i]
		if e.Id != "" {
			continue
		}

		fullPath := e.AbsPath
		if fullPath == "" {
			fullPath = e.RepoRelPath
		}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return updated, err
		}
		doc := frontmatter.Parse(string(data))

		// Skip bare markdown files with no frontmatter; those are handled as normal fix instructions.
		if doc.Title == "" && doc.Summary == "" && doc.Hash == "" {
			continue
		}

		newID, err := generateUniqueDocID(knownIDs)
		if err != nil {
			return updated, err
		}
		doc.Id = newID

		if err := os.WriteFile(fullPath, []byte(frontmatter.Serialize(&doc)), 0o644); err != nil {
			return updated, err
		}
		knownIDs[newID] = true
		updated++
	}

	return updated, nil
}

func generateUniqueDocID(existing map[string]bool) (string, error) {
	for range 16 {
		id, err := generateDocID()
		if err != nil {
			return "", err
		}
		if !existing[id] {
			return id, nil
		}
	}
	return "", errors.New("unable to generate unique doc id after retries")
}

func generateDocID() (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
