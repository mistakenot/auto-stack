// Package applypatch extracts the files a Codex apply_patch edit touches.
//
// Codex edits files with one tool, apply_patch, whose input is patch text in
// the grammar described in docs/reference/codex-home-reference.md ("apply_patch
// grammar"). The same text reaches three places: a hook payload
// (tool_input.command), a rollout custom_tool_call input, and string literals
// inside a code-mode exec script. Parse reads the first two; ScriptPatches
// finds patches in the third.
//
// Nothing here fails: malformed input yields whatever changes could be read.
// Paths are returned exactly as written in the patch (the live check found
// them absolute in hook payloads); callers relativize them.
//
// The package is stdlib only, like the rest of auto-shared.
package applypatch

import "strings"

// Kind is what a patch does to one file. The values match the "type" Codex
// writes in patch_apply_end and FileChange changes.
type Kind string

const (
	// Add creates a file.
	Add Kind = "add"
	// Update edits a file in place, or moves it when MovePath is set.
	Update Kind = "update"
	// Delete removes a file.
	Delete Kind = "delete"
)

// Change is one file a patch touches, in the order the patch names it.
type Change struct {
	Kind Kind   `json:"kind"`
	Path string `json:"path"`
	// MovePath is the destination of an Update followed by "*** Move to:".
	// Empty otherwise. Codex calls this move_path.
	MovePath string `json:"move_path,omitempty"`
}

const (
	addFile    = "*** Add File: "
	deleteFile = "*** Delete File: "
	updateFile = "*** Update File: "
	moveTo     = "*** Move to: "
	endOfFile  = "*** End of File"
)

// body is what the parser is reading between file headers.
type body int

const (
	bodyNone   body = iota // outside a file section: any line may be a header
	bodyAdd                // inside Add File: "+" lines continue it
	bodyUpdate             // inside Update File: context, "+", "-", "@@" lines continue it
)

// Parse returns the file changes in patch text, in order.
//
// It is lenient in the ways Codex's own parser is: surrounding whitespace,
// CRLF line endings, a heredoc wrapper (apply_patch <<'EOF' ... EOF), a
// missing Begin or End marker, and leading whitespace on a header line that
// follows an Add or Delete section. A header-like line inside an Update
// section that starts with a space is a context line, as in Codex, so file
// content never produces a phantom change. Several patches in one text are
// read in sequence.
func Parse(patch string) []Change {
	var (
		out   []Change
		state = bodyNone
		// justUpdated is the index in out of an Update whose header was the
		// previous line, so a following "*** Move to:" attaches to it.
		justUpdated = -1
	)
	for raw := range strings.SplitSeq(patch, "\n") {
		line := strings.TrimRight(raw, "\r")
		moveCandidate := justUpdated
		justUpdated = -1

		if continuesBody(state, line) {
			continue
		}
		state = bodyNone

		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, addFile):
			if p := headerPath(t, addFile); p != "" {
				out = append(out, Change{Kind: Add, Path: p})
			}
			state = bodyAdd
		case strings.HasPrefix(t, deleteFile):
			if p := headerPath(t, deleteFile); p != "" {
				out = append(out, Change{Kind: Delete, Path: p})
			}
		case strings.HasPrefix(t, updateFile):
			if p := headerPath(t, updateFile); p != "" {
				out = append(out, Change{Kind: Update, Path: p})
				justUpdated = len(out) - 1
			}
			state = bodyUpdate
		case strings.HasPrefix(t, moveTo):
			if moveCandidate >= 0 {
				out[moveCandidate].MovePath = headerPath(t, moveTo)
				state = bodyUpdate
			}
		}
		// Anything else outside a section (Begin/End markers, Environment ID,
		// heredoc lines, prose) carries no path and is skipped.
	}
	return out
}

// continuesBody reports whether line belongs to the section being read.
func continuesBody(state body, line string) bool {
	switch state {
	case bodyAdd:
		return strings.HasPrefix(line, "+")
	case bodyUpdate:
		if line == "" {
			// Codex reads an empty line in a hunk as empty context.
			return true
		}
		switch line[0] {
		case ' ', '+', '-':
			return true
		}
		return strings.HasPrefix(line, "@@") || strings.TrimSpace(line) == endOfFile
	}
	return false
}

// headerPath returns the path after a header marker. Line endings and
// surrounding whitespace are not part of a path.
func headerPath(trimmed, marker string) string {
	return strings.TrimSpace(strings.TrimPrefix(trimmed, marker))
}

// Paths returns every distinct path the changes touch, in order: a moved
// file contributes its source and then its destination. Use it where any
// touched path matters, such as matching lock Groups or doc paths.
func Paths(changes []Change) []string {
	seen := make(map[string]bool, len(changes))
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, c := range changes {
		add(c.Path)
		add(c.MovePath)
	}
	return out
}
