package secretscan

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// DiffArgs are the git arguments that produce the diff ScanDiff reads: the
// staged changes only, zero context, fixed a/ b/ prefixes whatever the user's
// diff config says, and no external diff or textconv driver in the way.
var DiffArgs = []string{
	"-c", "core.quotePath=false",
	"diff", "--cached", "--no-color", "--no-ext-diff", "--no-textconv",
	"--unified=0", "--diff-filter=ACMR", "--find-renames",
	"--src-prefix=a/", "--dst-prefix=b/",
}

// ScanDiff scans the added lines of a unified diff (as produced with
// DiffArgs) and the names of the files it adds, reporting each finding at its
// line in the new file. Removed and context lines are not scanned: a commit
// that deletes a secret must not be refused for it.
func ScanDiff(r io.Reader) ([]Finding, error) {
	var (
		out     []Finding
		file    string
		newLine int
		inHunk  bool
	)
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		raw, err := br.ReadString('\n')
		if raw == "" && err != nil {
			if err == io.EOF {
				return out, nil
			}
			return out, err
		}
		line := strings.TrimSuffix(raw, "\n")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			file, inHunk = "", false
		case !inHunk && strings.HasPrefix(line, "+++ "):
			name := strings.TrimPrefix(line, "+++ ")
			// Git ends an unquoted name containing a space with a tab
			// separator ("+++ b/some dir/id_rsa\t"); a quoted name never has
			// one, and a literal tab in a name forces quoting.
			if !strings.HasPrefix(name, `"`) {
				name = strings.TrimSuffix(name, "\t")
			}
			if name == "/dev/null" {
				file = ""
				break
			}
			name, uerr := unquote(name)
			if uerr != nil {
				return out, fmt.Errorf("parse diff file name %q: %w", line, uerr)
			}
			file = strings.TrimPrefix(name, "b/")
			out = append(out, ScanName(file)...)
		case !inHunk && (strings.HasPrefix(line, "rename to ") || strings.HasPrefix(line, "copy to ")):
			_, name, _ := strings.Cut(line, " to ")
			if name, uerr := unquote(name); uerr == nil {
				out = append(out, ScanName(name)...)
			}
		case !inHunk && strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ"):
			// "Binary files a/x and b/y differ": a binary file's content
			// is not scanned, but its name still is.
			body := strings.TrimSuffix(line, " differ")
			if i := strings.LastIndex(body, " and b/"); i >= 0 {
				out = append(out, ScanName(body[i+len(" and b/"):])...)
			} else if i := strings.LastIndex(body, ` and "b/`); i >= 0 {
				if name, uerr := unquote(body[i+len(" and "):]); uerr == nil {
					out = append(out, ScanName(strings.TrimPrefix(name, "b/"))...)
				}
			}
		case strings.HasPrefix(line, "@@ "):
			n, perr := hunkStart(line)
			if perr != nil {
				return out, perr
			}
			newLine, inHunk = n, true
		case inHunk && strings.HasPrefix(line, "+"):
			if file != "" {
				out = append(out, ScanLine(file, newLine, strings.TrimSuffix(line[1:], "\r"))...)
			}
			newLine++
		case inHunk && strings.HasPrefix(line, " "):
			newLine++
		}
		if err == io.EOF {
			return out, nil
		}
	}
}

// hunkStart reads the new-file start line from a hunk header
// "@@ -a[,b] +c[,d] @@".
func hunkStart(header string) (int, error) {
	_, rest, ok := strings.Cut(header, " +")
	if !ok {
		return 0, fmt.Errorf("parse hunk header %q", header)
	}
	end := strings.IndexAny(rest, ", ")
	if end < 0 {
		return 0, fmt.Errorf("parse hunk header %q", header)
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, fmt.Errorf("parse hunk header %q: %w", header, err)
	}
	return n, nil
}

// unquote undoes git's C-style quoting of a path ("b/a\tb"), which git
// applies to names with control characters, quotes or backslashes even with
// core.quotePath off.
func unquote(name string) (string, error) {
	if !strings.HasPrefix(name, `"`) {
		return name, nil
	}
	return strconv.Unquote(name)
}
