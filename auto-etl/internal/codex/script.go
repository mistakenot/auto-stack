package codex

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/mistakenot/auto-shared/applypatch"
)

// ScriptToolCall is one tool call inside a code-mode exec script. Commands
// and patches run by a script are not separate rollout calls, so this is how
// the mapping sees them.
type ScriptToolCall struct {
	// Tool is the called tool, such as exec_command or apply_patch.
	Tool string
	// Offset is the byte offset in the script where the call starts.
	Offset int
	// Raw is the argument source, unparsed.
	Raw string

	// Cmd is exec_command's cmd, decoded from the string literals that build
	// it. Empty when the value is not built from literals the reader can
	// follow; CmdResolved tells the two cases apart from an empty command.
	Cmd         string
	CmdResolved bool
	// Workdir is exec_command's workdir, when it is a literal.
	Workdir string

	// Patch is apply_patch's patch, from auto-shared/applypatch.
	Patch *applypatch.ScriptPatch
}

// ScriptToolCalls lists the tool calls a code-mode exec script makes, in
// source order, using applypatch's script scanner. exec_command's cmd may be
// written {cmd: "..."}, {"cmd": '...'}, {cmd: `...`}, a + concatenation or
// an array of literals, or as a variable (including the {cmd} shorthand)
// assigned a literal earlier in the script.
func ScriptToolCalls(script string) []ScriptToolCall {
	patches := map[int]applypatch.ScriptPatch{}
	for _, p := range applypatch.ScriptPatches(script) {
		patches[p.Offset] = p
	}
	calls := applypatch.ScriptCalls(script)
	out := make([]ScriptToolCall, 0, len(calls))
	for _, c := range calls {
		tc := ScriptToolCall{Tool: c.Tool, Offset: c.Offset, Raw: c.Raw}
		switch c.Tool {
		case ToolApplyPatch:
			if p, ok := patches[c.Offset]; ok {
				tc.Patch = &p
			}
		case ToolExecCommand:
			props := objectProps(c.Raw)
			if expr, ok := props["cmd"]; ok {
				tc.Cmd, tc.CmdResolved = evalExpr(expr, script, c.Offset, " ")
			}
			if expr, ok := props["workdir"]; ok {
				tc.Workdir, _ = evalExpr(expr, script, c.Offset, " ")
			}
		}
		out = append(out, tc)
	}
	return out
}

// objectProps reads the top-level properties of a JavaScript object literal,
// returning each value's source text. A shorthand property {cmd} maps to its
// own name, as an identifier expression.
func objectProps(src string) map[string]string {
	s := strings.TrimSpace(src)
	props := map[string]string{}
	if !strings.HasPrefix(s, "{") {
		return props
	}
	i := 1
	for i < len(s) {
		i = skipJSSpace(s, i)
		if i >= len(s) || s[i] == '}' {
			break
		}
		var key string
		switch {
		case s[i] == '"' || s[i] == '\'':
			v, end, ok := readJSLiteral(s, i)
			if !ok {
				return props
			}
			key, i = v, end
		case isJSIdentStart(s[i]):
			j := i
			for j < len(s) && isJSIdentPart(s[j]) {
				j++
			}
			key, i = s[i:j], j
		default:
			return props // computed keys, spreads: stop
		}
		i = skipJSSpace(s, i)
		if i < len(s) && (s[i] == ',' || s[i] == '}') {
			props[key] = key // shorthand
			if s[i] == ',' {
				i++
			}
			continue
		}
		if i >= len(s) || s[i] != ':' {
			return props
		}
		end := exprEndJS(s, i+1)
		props[key] = strings.TrimSpace(s[i+1 : end])
		i = end
		if i < len(s) && s[i] == ',' {
			i++
		}
	}
	return props
}

// evalExpr decodes an expression built from string literals: literals joined
// with +, an array of literals (joined with sep), or an identifier assigned
// such an expression before offset in script. ok is false otherwise.
func evalExpr(expr, script string, offset int, sep string) (string, bool) {
	return evalExprDepth(expr, script, offset, sep, 0)
}

func evalExprDepth(expr, script string, offset int, sep string, depth int) (string, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" || depth > 4 {
		return "", false
	}
	if isJSIdent(expr) {
		val, ok := lastAssignment(script[:min(offset, len(script))], expr)
		if !ok {
			return "", false
		}
		return evalExprDepth(val, script, offset, sep, depth+1)
	}
	if expr[0] == '[' && strings.HasSuffix(expr, "]") {
		var parts []string
		for _, el := range splitTopLevel(expr[1:len(expr)-1], ',') {
			if strings.TrimSpace(el) == "" {
				continue
			}
			v, ok := evalExprDepth(el, script, offset, sep, depth+1)
			if !ok {
				return "", false
			}
			parts = append(parts, v)
		}
		return strings.Join(parts, sep), true
	}
	var b strings.Builder
	for _, term := range splitTopLevel(expr, '+') {
		term = strings.TrimSpace(term)
		if term == "" {
			return "", false
		}
		if isJSIdent(term) {
			v, ok := evalExprDepth(term, script, offset, sep, depth+1)
			if !ok {
				return "", false
			}
			b.WriteString(v)
			continue
		}
		v, end, ok := readJSLiteral(term, 0)
		if !ok || strings.TrimSpace(term[end:]) != "" {
			return "", false
		}
		b.WriteString(v)
	}
	return b.String(), true
}

// lastAssignment finds the last `name = <expr>` in src (with or without
// const, let or var) and returns the expression's source.
func lastAssignment(src, name string) (string, bool) {
	re := regexp.MustCompile(`(?:^|[^A-Za-z0-9_$.])` + regexp.QuoteMeta(name) + `\s*=[^=>]`)
	locs := re.FindAllStringIndex(src, -1)
	if len(locs) == 0 {
		return "", false
	}
	start := locs[len(locs)-1][1] - 1 // the byte after '='
	end := min(exprEndJS(src, start), len(src))
	return strings.TrimSpace(src[start:end]), true
}

// exprEndJS returns where the expression starting at i ends: a ',' ';' or
// closing bracket at depth 0, or a newline at depth 0 when the expression so
// far does not end in an operator.
func exprEndJS(s string, i int) int {
	depth := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			_, end, ok := readJSLiteral(s, i)
			if !ok {
				return len(s)
			}
			i = end
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			if depth == 0 {
				return i
			}
			depth--
		case (c == ',' || c == ';') && depth == 0:
			return i
		case c == '\n' && depth == 0:
			before := strings.TrimSpace(s[:i])
			after := strings.TrimSpace(s[i:])
			if !strings.HasSuffix(before, "+") && !strings.HasPrefix(after, "+") && !strings.HasSuffix(before, "=") {
				return i
			}
		}
		i++
	}
	return i
}

// splitTopLevel splits s on sep outside literals and brackets.
func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			_, end, ok := readJSLiteral(s, i)
			if !ok {
				return append(parts, s[start:])
			}
			i = end
			continue
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == sep && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
		i++
	}
	return append(parts, s[start:])
}

// readJSLiteral decodes the string, single-quoted or template literal at
// s[i]. A template's ${...} substitutions are kept verbatim. ok is false when
// s[i] is not a quote or the literal is unterminated.
func readJSLiteral(s string, i int) (string, int, bool) {
	if i >= len(s) {
		return "", i, false
	}
	q := s[i]
	if q != '"' && q != '\'' && q != '`' {
		return "", i, false
	}
	var b strings.Builder
	j := i + 1
	for j < len(s) {
		c := s[j]
		switch {
		case c == q:
			return b.String(), j + 1, true
		case c == '\n' && q != '`':
			return "", j, false
		case c == '\\' && j+1 < len(s):
			j = readJSEscape(s, j, &b)
			continue
		case c == '$' && q == '`' && j+1 < len(s) && s[j+1] == '{':
			end := strings.IndexByte(s[j:], '}')
			if end < 0 {
				return "", len(s), false
			}
			b.WriteString(s[j : j+end+1])
			j += end + 1
			continue
		}
		b.WriteByte(c)
		j++
	}
	return "", len(s), false
}

// readJSEscape decodes the escape at s[i] == '\\' and returns the offset after it.
func readJSEscape(s string, i int, b *strings.Builder) int {
	c := s[i+1]
	switch c {
	case 'n':
		b.WriteByte('\n')
	case 't':
		b.WriteByte('\t')
	case 'r':
		b.WriteByte('\r')
	case 'b':
		b.WriteByte('\b')
	case 'f':
		b.WriteByte('\f')
	case 'v':
		b.WriteByte('\v')
	case '0':
		b.WriteByte(0)
	case '\n':
		// line continuation: nothing
	case 'x':
		if i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b.WriteRune(rune(n))
				return i + 4
			}
		}
		b.WriteByte(c)
	case 'u':
		if i+6 <= len(s) {
			var r string
			if json.Unmarshal([]byte(`"`+s[i:i+6]+`"`), &r) == nil {
				b.WriteString(r)
				return i + 6
			}
		}
		b.WriteByte(c)
	default:
		b.WriteByte(c)
	}
	return i + 2
}

func skipJSSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isJSIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isJSIdentPart(c byte) bool { return isJSIdentStart(c) || (c >= '0' && c <= '9') }

func isJSIdent(s string) bool {
	if s == "" || !isJSIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isJSIdentPart(s[i]) {
			return false
		}
	}
	return true
}
