package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"

	"github.com/datadyne-io/autodoc/internal/doctree"
	"github.com/datadyne-io/autodoc/internal/frontmatter"
	"github.com/datadyne-io/autodoc/internal/linkcheck"
)

func linkStatusString(s linkcheck.LinkStatus) string {
	switch s {
	case linkcheck.DocHashMismatch:
		return "doc_hash_mismatch"
	case linkcheck.ScopeHashMismatch:
		return "scope_hash_mismatch"
	case linkcheck.BothMismatch:
		return "both_mismatch"
	case linkcheck.OrphanedTag:
		return "orphaned_tag"
	case linkcheck.MalformedTag:
		return "malformed_tag"
	case linkcheck.SelfReferencingTag:
		return "self_referencing_tag"
	default:
		return "unknown"
	}
}

// DocJSON is the JSON representation of a doc entry.
type DocJSON struct {
	Path     string `json:"path"`
	ID       string `json:"id,omitempty"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	ReadWhen string `json:"read_when,omitempty"`
	Hash     string `json:"hash"`
}

// StaleDocJSON is the JSON representation of a stale doc.
type StaleDocJSON struct {
	Path     string   `json:"path"`
	ID       string   `json:"id,omitempty"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	ReadWhen string   `json:"read_when,omitempty"`
	Hash     string   `json:"hash"`
	Issues   []string `json:"issues"`
}

// FixIssueJSON is the JSON representation of a fix issue. Paths are
// repo-relative. Action is the same text the text mode prints after the
// arrow; Command is set where one command resolves the entry (docs and
// .autodoc files); NewTag is set for inline tags, which are edited by hand.
type FixIssueJSON struct {
	Type             string   `json:"type"`
	Path             string   `json:"path"`
	Line             int      `json:"line,omitempty"`
	Details          string   `json:"details"`
	Action           string   `json:"action,omitempty"`
	Command          string   `json:"command,omitempty"`
	DocPath          string   `json:"doc_path,omitempty"`
	CurrentDocHash   string   `json:"current_doc_hash,omitempty"`
	CurrentScopeHash string   `json:"current_scope_hash,omitempty"`
	NewTag           string   `json:"new_tag,omitempty"`
	Files            []string `json:"files,omitempty"`
}

// FixedResultJSON is the JSON representation of a fixed result.
type FixedResultJSON struct {
	Path    string `json:"path"`
	OldHash string `json:"oldHash"`
	NewHash string `json:"newHash"`
}

// WriteJSON writes a value as indented JSON to w.
func WriteJSON(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}

// TreeOutputJSON writes entries as a JSON array to w.
func TreeOutputJSON(w io.Writer, entries []doctree.Entry) error {
	docs := make([]DocJSON, 0, len(entries))
	for i := range entries {
		e := &entries[i]
		docs = append(docs, DocJSON{
			Path:     entryDisplayPath(e),
			ID:       e.Id,
			Title:    e.Title,
			Summary:  e.Summary,
			ReadWhen: e.ReadWhen,
			Hash:     e.Hash,
		})
	}
	return WriteJSON(w, docs)
}

// StaleOutputJSON writes stale files as a JSON array to w.
func StaleOutputJSON(w io.Writer, staleFiles []doctree.Entry) error {
	docs := make([]StaleDocJSON, 0, len(staleFiles))
	for i := range staleFiles {
		e := &staleFiles[i]
		var issues []string
		if e.Title == "" || e.Summary == "" {
			issues = append(issues, "missing_frontmatter")
		}
		expected := frontmatter.ComputeHash(&frontmatter.Doc{
			Title:   e.Title,
			Summary: e.Summary,
			Body:    e.Body,
		})
		if e.Hash != expected {
			issues = append(issues, "stale_hash")
		}
		if e.Title == "" {
			issues = append(issues, "default_title")
		}
		if e.ReadWhen == "" {
			issues = append(issues, "empty_read_when")
		}
		docs = append(docs, StaleDocJSON{
			Path:     entryDisplayPath(e),
			ID:       e.Id,
			Title:    e.Title,
			Summary:  e.Summary,
			ReadWhen: e.ReadWhen,
			Hash:     e.Hash,
			Issues:   issues,
		})
	}
	return WriteJSON(w, docs)
}

// FixOutputJSON writes all fix issues as a JSON array to w. Advisory folder
// link suggestions are included (type folder_link_suggestion) with their full
// file lists.
func FixOutputJSON(w io.Writer, r *FixResult) error {
	issues := make([]FixIssueJSON, 0, len(r.Damaged)+len(r.DocIssues)+len(r.LinkIssues)+len(r.FolderSuggestions))
	for _, d := range r.Damaged {
		e := damagedEntry(d)
		issues = append(issues, FixIssueJSON{
			Type:    e.JSONType,
			Path:    e.Path,
			Line:    e.Line,
			Details: "Non-Markdown file starts with an autodoc front matter block written by an older auto doc fixed",
			Action:  e.Action,
		})
	}
	for i := range r.DocIssues {
		d := &r.DocIssues[i]
		p := filepath.ToSlash(d.RepoRelPath)
		add := func(typ, details string) {
			issues = append(issues, FixIssueJSON{Type: typ, Path: p, Details: details, Action: docAction(d), Command: "auto doc fixed " + p})
		}
		if d.MissingFM {
			add("missing_frontmatter", "File has no frontmatter with title, summary, and hash fields")
		}
		if d.StaleHash {
			add("stale_hash", "Hash does not match content")
		}
		if d.DefaultTitle {
			add("default_title", "Title is empty or matches filename")
		}
		if d.EmptySummary {
			add("empty_summary", "summary is empty")
		}
		if d.EmptyReadWhen {
			add("empty_read_when", "read_when is empty")
		}
	}
	pending := pendingDocSet(r.DocIssues)
	for i := range r.LinkIssues {
		l := &r.LinkIssues[i]
		e := linkEntry(r.RootDir, l, pending)
		issues = append(issues, FixIssueJSON{
			Type:             e.JSONType,
			Path:             e.Path,
			Line:             e.Line,
			Details:          fmt.Sprintf("Tag at line %d: doc=%s@%s scope=%s", l.Tag.Line, l.Tag.DocId, l.Tag.DocHash, l.Tag.ScopeHash),
			Action:           e.Action,
			Command:          e.Command,
			DocPath:          e.DocPath,
			CurrentDocHash:   e.CurrentDocHash,
			CurrentScopeHash: e.CurrentScopeHash,
			NewTag:           e.NewTag,
		})
	}
	for _, s := range r.FolderSuggestions {
		details := fmt.Sprintf("%d files in %d folder(s) link doc %s inline; advisory: replace with one %s/.autodoc", len(s.Files), len(s.Folders), s.DocID, s.Dir)
		if len(s.Folders) > 1 {
			details += fmt.Sprintf("; note: %s/.autodoc would also cover untagged files and folders under %s/", s.Dir, s.Dir)
		}
		issues = append(issues, FixIssueJSON{
			Type:    "folder_link_suggestion",
			Path:    s.Dir,
			Details: details,
			Action:  fmt.Sprintf("optional: create %s/.autodoc with [autodoc"+"(%s@00000000, 00000000)], remove the inline tags from the listed files, then run: auto doc fixed %s/.autodoc", s.Dir, s.DocID, s.Dir),
			Files:   s.Files,
		})
	}
	return WriteJSON(w, issues)
}
