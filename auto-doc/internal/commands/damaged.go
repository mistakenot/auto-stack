package commands

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"github.com/datadyne-io/autodoc/internal/linkscan"
)

// damagedFrontMatterRegex matches the exact five-line block that `auto doc
// fixed` used to prepend to a non-Markdown file it was wrongly given
// (auto-6aon): a hash, an empty summary and an empty title.
var damagedFrontMatterRegex = regexp.MustCompile(`\A---\r?\nhash: "[0-9a-f]{8}"\r?\nsummary: ""\r?\ntitle: ""\r?\n---(\r?\n|\z)`)

// DamagedFile is a non-Markdown file that starts with the autodoc front
// matter block an older `auto doc fixed` wrote into it.
type DamagedFile struct {
	Path string // repo-relative, slash-separated
}

// findDamagedFiles lists repo files other than Markdown docs and .autodoc
// files whose first bytes are the autodoc front matter block. Only a small
// prefix of each file is read.
func findDamagedFiles(rootDir string) ([]DamagedFile, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	rels, err := linkscan.ListRepoFiles(absRoot)
	if err != nil {
		return nil, err
	}
	out := make([]DamagedFile, 0)
	buf := make([]byte, 96)
	for _, rel := range rels {
		if linkscan.IsMarkdownPath(rel) || linkscan.IsFolderLinkPath(rel) {
			continue
		}
		f, err := os.Open(filepath.Join(absRoot, rel))
		if err != nil {
			continue // deleted from the work tree, or a directory (submodule)
		}
		n, _ := io.ReadFull(f, buf)
		_ = f.Close()
		if damagedFrontMatterRegex.Match(buf[:n]) {
			out = append(out, DamagedFile{Path: filepath.ToSlash(rel)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
