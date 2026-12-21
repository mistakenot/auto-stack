package linkcheck

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/datadyne-io/autodoc/internal/doctree"
	"github.com/datadyne-io/autodoc/internal/linkscan"
)

type LinkStatus int

const (
	LinkOK LinkStatus = iota
	DocHashMismatch
	ScopeHashMismatch
	BothMismatch
	OrphanedTag
	MalformedTag
	SelfReferencingTag
)

// LinkIssue represents a single staleness finding.
type LinkIssue struct {
	Status           LinkStatus
	Tag              linkscan.Tag
	DocFile          string // relative path to doc file (empty if orphaned)
	CurrentDocHash   string // current doc hash
	CurrentScopeHash string // current scope hash
}

// Check compares code tags to docs and returns only non-OK issues.
func Check(tags []linkscan.Tag, docs []doctree.Entry) ([]LinkIssue, error) {
	docsByID := make(map[string]doctree.Entry, len(docs))
	docsByPath := make(map[string]doctree.Entry, len(docs))
	for i := range docs {
		d := &docs[i]
		if d.Id == "" {
			if d.AbsPath != "" {
				docsByPath[d.AbsPath] = *d
			}
			continue
		}
		if _, exists := docsByID[d.Id]; !exists {
			docsByID[d.Id] = *d
		}
		if d.AbsPath != "" {
			docsByPath[d.AbsPath] = *d
		}
	}

	fileCache := make(map[string]string)
	folderHashCache := make(map[string]string)
	issues := make([]LinkIssue, 0)

	for _, tag := range tags {
		if sourceDoc, ok := docsByPath[tag.FilePath]; ok && sourceDoc.Id != "" && sourceDoc.Id == tag.DocId {
			issues = append(issues, LinkIssue{
				Status:  SelfReferencingTag,
				Tag:     tag,
				DocFile: docPath(&sourceDoc),
			})
			continue
		}

		doc, found := docsByID[tag.DocId]
		if !found {
			issues = append(issues, LinkIssue{
				Status: OrphanedTag,
				Tag:    tag,
			})
			continue
		}

		scopeHash, err := scopeHashFor(&tag, fileCache, folderHashCache)
		if err != nil {
			return nil, err
		}

		docMismatch := tag.DocHash != doc.Hash
		scopeMismatch := tag.ScopeHash != scopeHash
		if !docMismatch && !scopeMismatch {
			continue
		}

		status := ScopeHashMismatch
		switch {
		case docMismatch && scopeMismatch:
			status = BothMismatch
		case docMismatch:
			status = DocHashMismatch
		}

		issues = append(issues, LinkIssue{
			Status:           status,
			Tag:              tag,
			DocFile:          docPath(&doc),
			CurrentDocHash:   doc.Hash,
			CurrentScopeHash: scopeHash,
		})
	}

	return issues, nil
}

// FormatTag renders a strict autodoc tag from its three parts.
func FormatTag(docID, docHash, scopeHash string) string {
	return fmt.Sprintf("[autodoc"+"(%s@%s, %s)]", docID, docHash, scopeHash)
}

// IssuesFromMalformed converts malformed scan findings into link issues.
func IssuesFromMalformed(malformed []linkscan.MalformedTag) []LinkIssue {
	issues := make([]LinkIssue, 0, len(malformed))
	for _, m := range malformed {
		issues = append(issues, LinkIssue{
			Status: MalformedTag,
			Tag: linkscan.Tag{
				FilePath: m.FilePath,
				Line:     m.Line,
				RawTag:   m.RawText,
			},
		})
	}
	return issues
}

func docPath(doc *doctree.Entry) string {
	if doc.RepoRelPath != "" {
		return doc.RepoRelPath
	}
	return doc.RelPath
}

// scopeHashFor computes a tag's current scope hash, caching file reads and
// per-folder hashes (several tags in one .autodoc share a folder).
func scopeHashFor(tag *linkscan.Tag, fileCache, folderCache map[string]string) (string, error) {
	if tag.ScopeKind == linkscan.ScopeKindFolder {
		dir := filepath.Dir(tag.FilePath)
		if h, ok := folderCache[dir]; ok {
			return h, nil
		}
		h, err := linkscan.ComputeFolderScopeHash(dir)
		if err != nil {
			return "", fmt.Errorf("folder scope hash %s: %w", dir, err)
		}
		folderCache[dir] = h
		return h, nil
	}

	content, ok := fileCache[tag.FilePath]
	if !ok {
		data, err := os.ReadFile(tag.FilePath)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", tag.FilePath, err)
		}
		content = string(data)
		fileCache[tag.FilePath] = content
	}

	scopeHash, err := linkscan.ComputeScopeHashFromContentForTag(content, tag)
	if err != nil {
		return "", fmt.Errorf("scope hash %s:%d: %w", tag.FilePath, tag.Line, err)
	}
	return scopeHash, nil
}
