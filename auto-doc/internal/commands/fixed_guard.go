package commands

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/datadyne-io/autodoc/internal/doctree"
	"github.com/datadyne-io/autodoc/internal/linkcheck"
	"github.com/datadyne-io/autodoc/internal/linkscan"
)

// FixedAcceptsLine names what `auto doc fixed` accepts. It is printed in the
// refusal, in `fixed --help` and in the `fix` footer so every surface agrees.
const FixedAcceptsLine = "auto doc fixed accepts Markdown docs and .autodoc files only"

// FixedInputKind classifies a path given to `auto doc fixed`.
type FixedInputKind int

const (
	FixedInputMarkdown FixedInputKind = iota
	FixedInputFolderLink
)

// RepoRoot returns the git top-level directory containing dir, or dir itself
// when dir is not inside a git work tree. Symlinks are resolved so paths can
// be compared reliably.
func RepoRoot(dir string) string {
	root := dir
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil {
		if top := strings.TrimSpace(string(out)); top != "" {
			root = top
		}
	}
	return resolvePath(root)
}

// InGitWorkTree reports whether dir is inside a git work tree.
func InGitWorkTree(dir string) bool {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--is-inside-work-tree").Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func resolvePath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// CheckFixedInput validates a path given to `auto doc fixed` before anything
// is read for writing. Only Markdown docs and .autodoc folder link files
// inside the repository are accepted. Any other file is refused with an error
// that is itself the guidance: what was given, why it is refused, and for each
// inline tag in it the correct new tag to write by hand. The file is never
// touched.
//
// absPath must be absolute; displayPath is what the user typed.
func CheckFixedInput(absPath, displayPath, rootDir, docsDir string, ignores []string) (FixedInputKind, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, fmt.Errorf("auto doc fixed: %s does not exist\n  %s; run `auto doc fix` to list what needs refreshing", displayPath, FixedAcceptsLine)
		}
		return 0, fmt.Errorf("auto doc fixed: %w\n  check the path and permissions, then rerun", err)
	}
	if info.IsDir() {
		return 0, fmt.Errorf("auto doc fixed: %s is a directory\n  %s; for a folder link run: auto doc fixed %s", displayPath, FixedAcceptsLine, filepath.ToSlash(filepath.Join(displayPath, linkscan.FolderLinkFileName)))
	}

	repoRoot := RepoRoot(rootDir)
	real := resolvePath(absPath)
	rel, relErr := filepath.Rel(repoRoot, real)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return 0, fmt.Errorf("%s; %s is outside the repository (%s)\n  pass a path inside the repository, e.g. auto doc fixed docs/<name>.md", FixedAcceptsLine, displayPath, repoRoot)
	}
	rel = filepath.ToSlash(rel)

	switch {
	case linkscan.IsFolderLinkPath(real):
		return FixedInputFolderLink, nil
	case linkscan.IsMarkdownPath(real):
		return FixedInputMarkdown, nil
	}

	data, err := os.ReadFile(real)
	if err != nil {
		return 0, err
	}
	return 0, refuseNonDoc(real, rel, data, repoRoot, rootDir, docsDir, ignores)
}

// refuseNonDoc builds the refusal for a file that is neither a Markdown doc
// nor a .autodoc file.
func refuseNonDoc(absPath, rel string, data []byte, repoRoot, rootDir, docsDir string, ignores []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s; %s is %s\n", FixedAcceptsLine, rel, describeFileKind(absPath, data))

	var scan linkscan.ScanResult
	linkscan.ScanSourceFile(absPath, data, &scan)
	type tagLine struct {
		line int
		text string
	}
	found := make([]tagLine, 0, len(scan.Tags)+len(scan.Malformed))
	add := func(line int, format string, args ...any) {
		found = append(found, tagLine{line, fmt.Sprintf("  %s:%d  ", rel, line) + fmt.Sprintf(format, args...)})
	}

	if len(scan.Tags) > 0 {
		entries, err := doctree.WalkRepo(rootDir, docsDir, ignores...)
		if err != nil {
			return fmt.Errorf("walking docs: %w", err)
		}
		docsByID := make(map[string]doctree.Entry, len(entries))
		for i := range entries {
			if entries[i].Id != "" {
				if _, ok := docsByID[entries[i].Id]; !ok {
					docsByID[entries[i].Id] = entries[i]
				}
			}
		}
		for i := range scan.Tags {
			tag := &scan.Tags[i]
			doc, ok := docsByID[tag.DocId]
			if !ok {
				add(tag.Line, "doc id %s not found; remove the tag or point it at a valid doc id", tag.DocId)
				continue
			}
			scope, err := linkscan.ComputeScopeHashFromContentForTag(string(data), tag)
			if err != nil {
				return err
			}
			newTag := linkcheck.FormatTag(tag.DocId, doc.Hash, scope)
			if newTag == tag.RawTag {
				add(tag.Line, "tag is already current")
				continue
			}
			add(tag.Line, "edit tag to %s", newTag)
		}
	}
	for _, m := range scan.Malformed {
		add(m.Line, "malformed tag; expected [autodoc"+"(<docId>@<docHash>, <scopeHash>)]")
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].line < found[j].line })
	for _, f := range found {
		b.WriteString(f.text)
		b.WriteString("\n")
	}

	if len(found) == 0 {
		b.WriteString("  no [autodoc(...)] tags in this file; nothing to refresh here\n")
	}
	if link := nearestFolderLink(absPath, repoRoot); link != "" {
		fmt.Fprintf(&b, "  this file is under folder link %s; if that link is stale, run: auto doc fixed %s\n", link, link)
	}
	if len(found) > 0 {
		b.WriteString("  inline tags are refreshed by hand; then rerun: auto doc fix")
	} else {
		b.WriteString("  to see what needs refreshing, run: auto doc fix")
	}
	return errors.New(b.String())
}

var dataExtensions = map[string]bool{
	".json": true, ".jsonl": true, ".ndjson": true, ".yaml": true, ".yml": true,
	".toml": true, ".xml": true, ".csv": true, ".txt": true,
}

func describeFileKind(path string, data []byte) string {
	probe := data
	if len(probe) > 8000 {
		probe = probe[:8000]
	}
	switch {
	case bytes.IndexByte(probe, 0) >= 0:
		return "a binary file"
	case dataExtensions[strings.ToLower(filepath.Ext(path))]:
		return "a data file"
	default:
		return "a source file"
	}
}

// nearestFolderLink returns the repo-relative path of the closest .autodoc in
// the file's folder or an ancestor up to the repo root, or "".
func nearestFolderLink(absPath, repoRoot string) string {
	dir := filepath.Dir(absPath)
	for {
		candidate := filepath.Join(dir, linkscan.FolderLinkFileName)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			if rel, err := filepath.Rel(repoRoot, candidate); err == nil {
				return filepath.ToSlash(rel)
			}
			return filepath.ToSlash(candidate)
		}
		if dir == repoRoot {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
