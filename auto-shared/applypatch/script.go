package applypatch

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ScriptCall is one tools.<name>(...) call found in a code-mode exec script.
type ScriptCall struct {
	// Tool is the called tool's name, such as apply_patch or exec_command.
	Tool string `json:"tool"`
	// Offset is the byte offset in the script where the call starts.
	Offset int `json:"offset"`
	// Raw is the argument source between the call's parentheses, unparsed.
	Raw string `json:"raw"`
}

// ScriptPatch is one apply_patch call found in a code-mode exec script.
type ScriptPatch struct {
	// Offset is the byte offset in the script where the call starts.
	Offset int `json:"offset"`
	// Text is the decoded patch text. It is empty when the argument is not
	// built from string literals the scanner can follow (for example, a
	// patch read from a file or returned by a function).
	Text string `json:"text"`
	// Changes are the files Text touches; see Parse.
	Changes []Change `json:"changes"`
}

// ScriptCalls returns the tool calls a code-mode exec script makes, in source
// order. A call is tools.name(...), tools?.name(...) or tools["name"](...)
// outside a string or comment. Calls nested inside another call's arguments
// are included.
//
// The scanner is a small JavaScript tokenizer, not a parser: it knows string,
// template and comment syntax well enough to find calls and their argument
// text, and never fails. Unterminated input yields the calls read so far.
func ScriptCalls(script string) []ScriptCall {
	calls, _ := scan(script)
	return calls
}

// ScriptPatches returns the patches a code-mode exec script applies, one per
// tools.apply_patch call, in source order.
//
// The argument may be a string, single-quoted or template literal, literals
// joined with +, an array of lines (each element becomes one line), or a
// variable assigned one of those earlier in the script. A template
// substitution such as ${name} is kept verbatim in Text.
func ScriptPatches(script string) []ScriptPatch {
	calls, skip := scan(script)
	var out []ScriptPatch
	for _, c := range calls {
		if c.Tool != "apply_patch" {
			continue
		}
		text, ok := literalText(c.Raw)
		if !ok {
			text = resolveIdent(script, c, skip)
		}
		out = append(out, ScriptPatch{Offset: c.Offset, Text: text, Changes: Parse(text)})
	}
	return out
}

// span is the byte range [start, end) of a string literal or comment in the
// script: text that is not code.
type span struct{ start, end int }

// scan walks the script once, returning its tool calls and the spans of its
// string literals and comments.
func scan(s string) ([]ScriptCall, []span) {
	return scanAt(s, 0)
}

// scanAt scans s, which starts at byte base of the whole script, and reports
// offsets relative to the whole script.
func scanAt(s string, base int) ([]ScriptCall, []span) {
	var (
		calls []ScriptCall
		skip  []span
	)
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			_, end := readLiteral(s, i)
			skip = append(skip, span{base + i, base + end})
			if c == '`' {
				// A template's ${...} substitutions are code: a tool call
				// inside one runs.
				for _, sub := range templateSubs(s, i, end) {
					subCalls, subSkip := scanAt(s[sub.start:sub.end], base+sub.start)
					calls = append(calls, subCalls...)
					skip = append(skip, subSkip...)
				}
			}
			i = end
		case c == '/' && i+1 < len(s) && (s[i+1] == '/' || s[i+1] == '*'):
			end := skipComment(s, i)
			skip = append(skip, span{base + i, base + end})
			i = end
		case isIdentStart(c):
			start := i
			i = readIdent(s, i)
			if s[start:i] != "tools" {
				continue
			}
			if call, next, ok := readToolCall(s, start, i); ok {
				call.Offset += base
				calls = append(calls, call)
				// Continue inside the arguments, so nested calls and the
				// argument's literal spans are seen too.
				i = next
			}
		default:
			i++
		}
	}
	return calls, skip
}

// templateSubs returns the ranges of the ${...} substitution expressions in
// the template literal s[start:end], braces excluded.
func templateSubs(s string, start, end int) []span {
	var out []span
	j := start + 1
	for j < end {
		switch {
		case s[j] == '\\':
			j += 2
		case s[j] == '$' && j+1 < end && s[j+1] == '{':
			e := min(matchClose(s, j+1), end)
			out = append(out, span{j + 2, e})
			j = e + 1
		default:
			j++
		}
	}
	return out
}

// readToolCall reads the rest of tools.<name>( starting just after "tools"
// at i. It returns the call and the offset of the first argument byte.
func readToolCall(s string, start, i int) (ScriptCall, int, bool) {
	i = skipSpace(s, i)
	var name string
	switch {
	case strings.HasPrefix(s[i:], "?.") || strings.HasPrefix(s[i:], "."):
		if s[i] == '?' {
			i++
		}
		i = skipSpace(s, i+1)
		j := readIdent(s, i)
		if j == i {
			return ScriptCall{}, 0, false
		}
		name, i = s[i:j], j
	case i < len(s) && s[i] == '[':
		i = skipSpace(s, i+1)
		if i >= len(s) || (s[i] != '"' && s[i] != '\'' && s[i] != '`') {
			return ScriptCall{}, 0, false
		}
		name, i = readLiteral(s, i)
		i = skipSpace(s, i)
		if i >= len(s) || s[i] != ']' {
			return ScriptCall{}, 0, false
		}
		i++
	default:
		return ScriptCall{}, 0, false
	}
	i = skipSpace(s, i)
	if i >= len(s) || s[i] != '(' {
		return ScriptCall{}, 0, false
	}
	argStart := i + 1
	argEnd := matchClose(s, i)
	return ScriptCall{Tool: name, Offset: start, Raw: s[argStart:argEnd]}, argStart, true
}

// matchClose returns the offset of the bracket closing the one at open, or
// len(s) when it is never closed. Strings, templates and comments are skipped.
func matchClose(s string, open int) int {
	depth := 0
	i := open
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			_, i = readLiteral(s, i)
			continue
		case c == '/' && i+1 < len(s) && (s[i+1] == '/' || s[i+1] == '*'):
			i = skipComment(s, i)
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return len(s)
}

// literalText decodes the string literals in an expression and joins them:
// literals separated by a comma (array elements) are joined with a newline,
// any others (+ concatenation) directly. ok is false when there is none.
func literalText(expr string) (string, bool) {
	var (
		b     strings.Builder
		found bool
		comma bool
	)
	i := 0
	for i < len(expr) {
		c := expr[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			v, end := readLiteral(expr, i)
			if found && comma {
				b.WriteByte('\n')
			}
			b.WriteString(v)
			found, comma = true, false
			i = end
		case c == '/' && i+1 < len(expr) && (expr[i+1] == '/' || expr[i+1] == '*'):
			i = skipComment(expr, i)
		case c == ',':
			comma = true
			i++
		case c == '(' && isCallParen(expr, i):
			// A function's arguments are not part of the value:
			// readFile("x.patch") or the separator in .join("\n").
			i = matchClose(expr, i) + 1
		default:
			i++
		}
	}
	return b.String(), found
}

// isCallParen reports whether the '(' at i opens a call's arguments: the last
// non-space byte before it ends a name or a call. A grouping parenthesis
// follows an operator or starts the expression.
func isCallParen(s string, i int) bool {
	j := i - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
		j--
	}
	if j < 0 {
		return false
	}
	c := s[j]
	return c == ')' || c == ']' || isIdentStart(c) || (c >= '0' && c <= '9')
}

var identRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// resolveIdent follows an apply_patch argument that is a bare variable to
// its last assignment before the call, and decodes the literals assigned.
// It returns "" when the argument is not a variable or the value cannot be
// followed.
func resolveIdent(s string, c ScriptCall, skip []span) string {
	name := strings.TrimSpace(c.Raw)
	if !identRe.MatchString(name) {
		return ""
	}
	re := regexp.MustCompile(`(?:^|[^A-Za-z0-9_$.])` + regexp.QuoteMeta(name) + `\s*=`)
	best := -1
	for _, m := range re.FindAllStringIndex(s[:c.Offset], -1) {
		eq := m[1] // just past "="
		if eq < len(s) && (s[eq] == '=' || s[eq] == '>') {
			continue // == or =>
		}
		if inSpan(m[0]+1, skip) {
			continue
		}
		best = eq
	}
	if best < 0 {
		return ""
	}
	text, _ := literalText(s[best:exprEnd(s, best)])
	return text
}

func inSpan(i int, skip []span) bool {
	for _, l := range skip {
		if i >= l.start && i < l.end {
			return true
		}
	}
	return false
}

// exprEnd returns where the expression starting at i ends: a ';' or closing
// bracket at depth 0, or a newline at depth 0 that does not continue the
// expression (the line before ends in an operator, or the next starts with
// one).
func exprEnd(s string, i int) int {
	depth := 0
	last := byte('=')
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			_, i = readLiteral(s, i)
			last = '"'
			continue
		case c == '/' && i+1 < len(s) && (s[i+1] == '/' || s[i+1] == '*'):
			i = skipComment(s, i)
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			if depth == 0 {
				return i
			}
			depth--
		case c == ';' && depth == 0:
			return i
		case c == '\n' && depth == 0:
			if !strings.ContainsRune("+,([{=", rune(last)) {
				next := skipSpace(s, i)
				if next >= len(s) || !strings.ContainsRune("+.)]}", rune(s[next])) {
					return i
				}
			}
		}
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			last = c
		}
		i++
	}
	return len(s)
}

// readLiteral decodes the string, single-quoted or template literal at i and
// returns its value and the offset just past it. A quoted string ends at an
// unescaped newline as well as its quote, so a stray quote cannot swallow the
// rest of the script. A template keeps each ${...} substitution verbatim.
func readLiteral(s string, i int) (string, int) {
	q := s[i]
	i++
	var b strings.Builder
	for i < len(s) {
		c := s[i]
		switch {
		case c == q:
			return b.String(), i + 1
		case c == '\n' && q != '`':
			return b.String(), i
		case c == '\\':
			i = readEscape(s, i, &b)
			continue
		case q == '`' && c == '$' && i+1 < len(s) && s[i+1] == '{':
			end := matchClose(s, i+1)
			if end < len(s) {
				end++
			}
			b.WriteString(s[i:end])
			i = end
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), len(s)
}

// readEscape decodes the escape sequence at s[i] == '\\' into b and returns
// the offset after it.
func readEscape(s string, i int, b *strings.Builder) int {
	if i+1 >= len(s) {
		return len(s)
	}
	c := s[i+1]
	i += 2
	switch c {
	case 'n':
		b.WriteByte('\n')
	case 'r':
		b.WriteByte('\r')
	case 't':
		b.WriteByte('\t')
	case 'b':
		b.WriteByte('\b')
	case 'f':
		b.WriteByte('\f')
	case 'v':
		b.WriteByte('\v')
	case '0':
		b.WriteByte(0)
	case '\n':
		// Line continuation: nothing.
	case '\r':
		if i < len(s) && s[i] == '\n' {
			i++
		}
	case 'x':
		if r, ok := hexRune(s, i, 2); ok {
			b.WriteRune(r)
			return i + 2
		}
		b.WriteByte('x')
	case 'u':
		if i < len(s) && s[i] == '{' {
			if end := strings.IndexByte(s[i:], '}'); end > 1 && end <= 7 {
				if r, ok := hexRune(s, i+1, end-1); ok {
					b.WriteRune(r)
					return i + end + 1
				}
			}
		} else if r, ok := hexRune(s, i, 4); ok {
			b.WriteRune(r)
			return i + 4
		}
		b.WriteByte('u')
	default:
		// \\, \", \', \` and any other character stand for themselves.
		// Copy a whole UTF-8 rune so a multibyte character is not split.
		_, size := utf8.DecodeRuneInString(s[i-1:])
		b.WriteString(s[i-1 : i-1+size])
		return i - 1 + size
	}
	return i
}

func hexRune(s string, i, n int) (rune, bool) {
	if n <= 0 || i+n > len(s) {
		return 0, false
	}
	v, err := strconv.ParseUint(s[i:i+n], 16, 32)
	if err != nil || v > utf8.MaxRune {
		return 0, false
	}
	return rune(v), true
}

// skipComment skips the // or /* comment at i.
func skipComment(s string, i int) int {
	if s[i+1] == '/' {
		if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
			return i + j
		}
		return len(s)
	}
	if j := strings.Index(s[i+2:], "*/"); j >= 0 {
		return i + 2 + j + 2
	}
	return len(s)
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func readIdent(s string, i int) int {
	for i < len(s) && (isIdentStart(s[i]) || (s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	return i
}
