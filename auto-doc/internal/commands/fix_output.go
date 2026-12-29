package commands

import (
	"fmt"
	"io"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/datadyne-io/autodoc/internal/linkcheck"
	"github.com/datadyne-io/autodoc/internal/linkscan"
)

// Agents read `auto doc fix` through grep, head and tail (auto-0bna usage
// data), so every to-do is ONE self-contained line: a label, the location and
// the action. Detail lines may follow but are never needed to act. The last
// four lines are a footer that survives tail: counts, the workflow, what
// `fixed` accepts and where the guide is.

// WorkflowLine is the one link-refresh workflow every auto doc surface states.
const WorkflowLine = "review the doc against the change → edit the doc if needed → auto doc fixed <doc.md> → refresh links (hand-edit inline tags to the printed tag; auto doc fixed <folder>/.autodoc for folder links) → rerun auto doc fix until clean"

// subAgentThreshold is the number of stale docs above which `fix` suggests
// splitting the doc work across sub-agents.
const subAgentThreshold = 5

// maxNamedFolderSuggestions caps how many folder link suggestions are named on
// the one summary line; beyond it only the count is printed.
const maxNamedFolderSuggestions = 3

const malformedTagHint = "[autodoc" + "(<docId>@<docHash>, <scopeHash>)]"

// fixEntry is one to-do item, shared by the text and JSON renderers.
type fixEntry struct {
	Label            string // DAMAGED, DOC STALE, LINK STALE, LINK ORPHANED, LINK ERROR
	JSONType         string
	Path             string // repo-relative, slash-separated
	Line             int    // 0 for whole-file entries
	Location         string // what the text header prints
	Action           string
	Details          []string
	DocPath          string
	CurrentDocHash   string
	CurrentScopeHash string
	NewTag           string
	Command          string
	review           bool // a stale link whose doc must be reviewed
}

func (e *fixEntry) header() string {
	return fmt.Sprintf("%-11s %s  → %s", e.Label, e.Location, e.Action)
}

// docAction says what to do for a doc that needs attention.
func docAction(iss *docIssue) string {
	cmd := "auto doc fixed " + filepath.ToSlash(iss.RepoRelPath)
	if iss.MissingFM {
		return "add front matter (title, summary, read_when), then run: " + cmd
	}
	set := make([]string, 0, 3)
	if iss.DefaultTitle {
		set = append(set, "title")
	}
	if iss.EmptySummary {
		set = append(set, "summary")
	}
	if iss.EmptyReadWhen {
		set = append(set, "read_when")
	}
	if len(set) > 0 {
		return "set " + strings.Join(set, ", ") + ", then run: " + cmd
	}
	return "review title and summary against the content, then run: " + cmd
}

func damagedEntry(d DamagedFile) fixEntry {
	return fixEntry{
		Label:    "DAMAGED",
		JSONType: "damaged_front_matter",
		Path:     d.Path,
		Line:     1,
		Location: d.Path + ":1-5",
		Action:   damagedAction(d.Path),
	}
}

func damagedAction(p string) string {
	return "delete the autodoc front matter block (lines 1-5), or restore: git restore -- " + p
}

// linkEntries turns link issues into entries. pendingDocs holds docs that
// are themselves stale: their hash changes once fixed, so a new tag printed
// now would be wrong.
func linkEntries(rootDir string, issues []linkcheck.LinkIssue, pendingDocs map[string]bool) []fixEntry {
	out := make([]fixEntry, 0, len(issues))
	for i := range issues {
		out = append(out, linkEntry(rootDir, &issues[i], pendingDocs))
	}
	return out
}

func relToRoot(rootDir, p string) string {
	if rel, err := filepath.Rel(rootDir, p); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(p)
}

func linkEntry(rootDir string, issue *linkcheck.LinkIssue, pendingDocs map[string]bool) fixEntry {
	tag := &issue.Tag
	src := relToRoot(rootDir, tag.FilePath)
	e := fixEntry{
		Path:     src,
		Line:     tag.Line,
		Location: fmt.Sprintf("%s:%d", src, tag.Line),
		JSONType: linkStatusString(issue.Status),
		DocPath:  filepath.ToSlash(issue.DocFile),
	}

	switch issue.Status {
	case linkcheck.OrphanedTag:
		e.Label = "LINK ORPHANED"
		e.Action = fmt.Sprintf("doc id %s not found; remove the tag or point it at a valid doc id", tag.DocId)
		e.Details = []string{"  tag: " + tag.RawTag}
		return e
	case linkcheck.MalformedTag:
		e.Label = "LINK ERROR"
		e.Action = "malformed tag; rewrite it as " + malformedTagHint
		e.Details = []string{"  text: " + strings.TrimSpace(tag.RawTag)}
		return e
	case linkcheck.SelfReferencingTag:
		e.Label = "LINK ERROR"
		e.Action = "tag points at the doc it sits in; remove it or point it at a different doc id"
		e.Details = []string{"  tag: " + tag.RawTag}
		return e
	}

	// A stale link: doc hash, scope hash or both differ.
	e.Label = "LINK STALE"
	e.review = true
	e.CurrentDocHash = issue.CurrentDocHash
	e.CurrentScopeHash = issue.CurrentScopeHash
	docCmd := "auto doc fixed " + e.DocPath
	isFolder := tag.ScopeKind == linkscan.ScopeKindFolder
	pending := pendingDocs[e.DocPath]

	if isFolder {
		e.Command = "auto doc fixed " + src
		if pending {
			e.Action = fmt.Sprintf("review %s, run: %s, then run: %s", e.DocPath, docCmd, e.Command)
		} else {
			e.Action = fmt.Sprintf("review %s, then run: %s", e.DocPath, e.Command)
		}
	} else {
		if pending {
			e.Action = fmt.Sprintf("review %s, run: %s, then rerun auto doc fix for this tag's new hashes", e.DocPath, docCmd)
		} else {
			e.NewTag = linkcheck.FormatTag(tag.DocId, issue.CurrentDocHash, issue.CurrentScopeHash)
			e.Action = fmt.Sprintf("review %s, then hand-edit tag to %s", e.DocPath, e.NewTag)
			if tag.ScopeKind == linkscan.ScopeKindIndent {
				e.Action += " (do not run auto doc fixed on this file)"
			}
		}
	}

	var why string
	codeSide := src
	if isFolder {
		codeSide = path.Dir(src) + "/"
	}
	diffPaths := make([]string, 0, 2)
	switch issue.Status {
	case linkcheck.ScopeHashMismatch:
		why = "code changed"
		diffPaths = append(diffPaths, codeSide)
	case linkcheck.DocHashMismatch:
		why = "doc changed"
		diffPaths = append(diffPaths, e.DocPath)
	default:
		why = "doc and code changed"
		diffPaths = append(diffPaths, codeSide, e.DocPath)
	}
	if isFolder {
		why = strings.Replace(why, "code changed", "code under "+codeSide+" changed", 1)
	}
	e.Details = []string{
		fmt.Sprintf("  why: %s since the tag was written; tag was %s", why, tag.RawTag),
		fmt.Sprintf("  diff: c=$(git log -1 --format=%%h -S'%s' -- %s) && git diff $c -- %s", tag.RawTag, src, strings.Join(diffPaths, " ")),
	}
	return e
}

func docEntries(issues []docIssue) []fixEntry {
	out := make([]fixEntry, 0, len(issues))
	for i := range issues {
		iss := &issues[i]
		p := filepath.ToSlash(iss.RepoRelPath)
		out = append(out, fixEntry{
			Label:    "DOC STALE",
			Path:     p,
			Location: p,
			Action:   docAction(iss),
			Command:  "auto doc fixed " + p,
		})
	}
	return out
}

// pendingDocSet lists docs whose hash will change once they are fixed.
func pendingDocSet(issues []docIssue) map[string]bool {
	out := make(map[string]bool, len(issues))
	for _, iss := range issues {
		if iss.MissingFM || iss.StaleHash || iss.DefaultTitle || iss.EmptySummary {
			out[filepath.ToSlash(iss.RepoRelPath)] = true
		}
	}
	return out
}

// countsLine summarises a result in one line, naming only non-zero counts.
func (r *FixResult) countsLine() string {
	stale, other := 0, 0
	docs := make(map[string]bool)
	for i := range r.LinkIssues {
		switch r.LinkIssues[i].Status {
		case linkcheck.DocHashMismatch, linkcheck.ScopeHashMismatch, linkcheck.BothMismatch:
			stale++
			docs[r.LinkIssues[i].DocFile] = true
		default:
			other++
		}
	}
	parts := make([]string, 0, 4)
	if n := len(r.Damaged); n > 0 {
		parts = append(parts, fmt.Sprintf("%d damaged file(s)", n))
	}
	if n := len(r.DocIssues); n > 0 {
		parts = append(parts, fmt.Sprintf("%d stale doc(s)", n))
	}
	if stale > 0 {
		parts = append(parts, fmt.Sprintf("%d stale link(s) across %d doc(s) to review", stale, len(docs)))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("%d other link problem(s)", other))
	}
	if len(parts) == 0 {
		return "no issues"
	}
	return strings.Join(parts, ", ")
}

// WriteFixText renders a fix result for agents and people.
func WriteFixText(w io.Writer, r *FixResult, parallelism int) {
	if !r.HasIssues() {
		fmt.Fprintln(w, "All documentation files are up to date. No fixes needed.")
		if line := folderSuggestionLine(r.FolderSuggestions); line != "" {
			fmt.Fprintln(w, line)
		}
		return
	}

	fmt.Fprintln(w, "auto doc fix: one line per to-do (location → action); counts and workflow are at the end.")

	if len(r.Damaged) > 0 {
		fmt.Fprintln(w)
		for _, d := range r.Damaged {
			e := damagedEntry(d)
			fmt.Fprintln(w, e.header())
		}
	}

	if len(r.DocIssues) > 0 {
		fmt.Fprintln(w)
		missingFM := false
		entries := docEntries(r.DocIssues)
		for i := range entries {
			fmt.Fprintln(w, entries[i].header())
			missingFM = missingFM || r.DocIssues[i].MissingFM
		}
		if missingFM {
			fmt.Fprintln(w, `  front matter: ---, title: "…", summary: "…", read_when: "…", --- (auto doc manages id and hash)`)
		}
		writeSubAgentGroups(w, r.DocIssues, parallelism)
	}

	if len(r.LinkIssues) > 0 {
		writeLinkGroups(w, linkEntries(r.RootDir, r.LinkIssues, pendingDocSet(r.DocIssues)))
	}

	if line := folderSuggestionLine(r.FolderSuggestions); line != "" {
		fmt.Fprintln(w)
		fmt.Fprintln(w, line)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Summary: "+r.countsLine())
	fmt.Fprintln(w, "Workflow: "+WorkflowLine)
	fmt.Fprintln(w, FixedAcceptsLine+"; inline tags are edited by hand. After docs change: auto doc agents")
	fmt.Fprintln(w, "Guide: auto doc quickstart")
}

// writeLinkGroups prints stale links grouped by doc, so each doc is read once
// against all of its changes, then every other link problem.
func writeLinkGroups(w io.Writer, entries []fixEntry) {
	byDoc := make(map[string][]fixEntry)
	others := make([]fixEntry, 0)
	for i := range entries {
		if entries[i].review {
			byDoc[entries[i].DocPath] = append(byDoc[entries[i].DocPath], entries[i])
		} else {
			others = append(others, entries[i])
		}
	}
	docs := make([]string, 0, len(byDoc))
	for d := range byDoc {
		docs = append(docs, d)
	}
	sort.Strings(docs)
	for _, d := range docs {
		group := byDoc[d]
		fmt.Fprintln(w)
		fmt.Fprintf(w, "REVIEW %s  (%d stale link(s): read it once, against all of these changes)\n", d, len(group))
		writeEntries(w, group)
	}
	if len(others) > 0 {
		fmt.Fprintln(w)
		writeEntries(w, others)
	}
}

func writeEntries(w io.Writer, entries []fixEntry) {
	for i := range entries {
		fmt.Fprintln(w, entries[i].header())
		for _, l := range entries[i].Details {
			fmt.Fprintln(w, l)
		}
	}
}

// writeSubAgentGroups suggests splitting doc work across sub-agents, only
// when there is enough of it to be worth it.
func writeSubAgentGroups(w io.Writer, issues []docIssue, parallelism int) {
	if len(issues) <= subAgentThreshold {
		return
	}
	n := min(max(parallelism, 1), len(issues))
	groups := make([][]string, n)
	for i := range issues {
		groups[i%n] = append(groups[i%n], filepath.ToSlash(issues[i].RepoRelPath))
	}
	fmt.Fprintf(w, "  %d docs: you may split them across %d sub-agents (a cheaper model is fine), one group each:\n", len(issues), n)
	for i, g := range groups {
		fmt.Fprintf(w, "  group %d of %d: %s\n", i+1, n, strings.Join(g, " "))
	}
}

// folderSuggestionLine summarises advisory folder link suggestions in one
// line; the full list is in `auto doc fix --json`.
func folderSuggestionLine(suggestions []FolderLinkSuggestion) string {
	if len(suggestions) == 0 {
		return ""
	}
	const tail = " could use one .autodoc instead of inline tags; list: auto doc fix --json; how: auto doc quickstart"
	if len(suggestions) > maxNamedFolderSuggestions {
		return fmt.Sprintf("FOLDER LINK (optional): %d folders%s", len(suggestions), tail)
	}
	names := make([]string, 0, len(suggestions))
	for _, s := range suggestions {
		if len(s.Folders) > 1 {
			names = append(names, fmt.Sprintf("%s/ (doc %s, %d files across %d folders)", s.Dir, s.DocID, len(s.Files), len(s.Folders)))
		} else {
			names = append(names, fmt.Sprintf("%s/ (doc %s, %d files)", s.Dir, s.DocID, len(s.Files)))
		}
	}
	return "FOLDER LINK (optional): " + strings.Join(names, ", ") + tail
}
