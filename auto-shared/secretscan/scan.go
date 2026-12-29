package secretscan

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"path"
	"strings"
)

// Finding is one secret the scanner found. It never carries the secret: only
// a redacted preview and a fingerprint that an allowlist entry can name.
type Finding struct {
	Path        string `json:"path"`
	Line        int    `json:"line"`
	Rule        string `json:"rule"`
	Description string `json:"description"`
	// Preview is the first few characters of the match followed by an
	// ellipsis, enough to find it in the file without printing it whole.
	Preview string `json:"preview"`
	// Fingerprint is the first 16 hex characters of the SHA-256 of the
	// matched value; an allowlist entry uses it to allow one value only.
	Fingerprint string `json:"fingerprint"`
}

// Fingerprint returns the allowlist fingerprint of a matched value.
func Fingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// preview shows at most four characters of v; short values show fewer so a
// preview never gives away most of the value.
func preview(v string) string {
	n := min(4, len(v)/4)
	return v[:n] + "…"
}

// ScanLine returns the findings of every line rule in one line of text.
func ScanLine(filePath string, lineNo int, line string) []Finding {
	var out []Finding
	var spans [][2]int // value spans already reported, for fallback rules
	lower := strings.ToLower(line)
	for _, r := range lineRules {
		if !hasAny(lower, r.keywords) {
			continue
		}
		idx := r.re.SubexpIndex("secret")
		for _, m := range r.re.FindAllStringSubmatchIndex(line, -1) {
			start, end := m[0], m[1]
			if idx > 0 && m[2*idx] >= 0 {
				start, end = m[2*idx], m[2*idx+1]
			}
			value := line[start:end]
			if r.check != nil && !r.check(value) {
				continue
			}
			if r.fallback && overlaps(spans, start, end) {
				continue
			}
			spans = append(spans, [2]int{start, end})
			out = append(out, Finding{
				Path: filePath, Line: lineNo, Rule: r.ID, Description: r.Description,
				Preview: preview(value), Fingerprint: Fingerprint(value),
			})
		}
	}
	return out
}

// ScanName returns the findings of every file-name rule for a path. A file
// finding has line 0 and the fingerprint of the path.
func ScanName(filePath string) []Finding {
	var out []Finding
	base := path.Base(filePath)
	for _, r := range fileRules {
		if r.match(base) {
			out = append(out, Finding{
				Path: filePath, Rule: r.ID, Description: r.Description,
				Preview: base, Fingerprint: Fingerprint(filePath),
			})
		}
	}
	return out
}

// ScanText scans every line of r, numbering lines from 1.
func ScanText(filePath string, r io.Reader) ([]Finding, error) {
	var out []Finding
	br := bufio.NewReader(r)
	for lineNo := 1; ; lineNo++ {
		line, err := br.ReadString('\n')
		if line != "" {
			out = append(out, ScanLine(filePath, lineNo, strings.TrimRight(line, "\r\n"))...)
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

func hasAny(lower string, keywords []string) bool {
	if len(keywords) == 0 {
		return true
	}
	for _, k := range keywords {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

func overlaps(spans [][2]int, start, end int) bool {
	for _, sp := range spans {
		if start < sp[1] && sp[0] < end {
			return true
		}
	}
	return false
}
