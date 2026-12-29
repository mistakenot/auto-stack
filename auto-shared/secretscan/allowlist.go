package secretscan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// AllowlistPath is the repo-relative path of the reviewed allowlist.
const AllowlistPath = ".auto/secretscan/allowlist.json"

// Allowlist is the reviewed set of findings the scanner lets through.
type Allowlist struct {
	Entries []Entry `json:"entries"`
}

// Entry allows one rule in one file: a single value when Fingerprint is set,
// otherwise every match of that rule in that file. It always carries the
// reason it is safe; there are no path globs, so no blanket excludes.
type Entry struct {
	Rule        string `json:"rule"`
	Path        string `json:"path"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Reason      string `json:"reason"`
}

// ValidationError is one structured problem in an allowlist.
type ValidationError struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Field   string `json:"field"`
	Message string `json:"message"`
	Value   string `json:"value,omitempty"`
}

func (e ValidationError) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.Path, e.Field, e.Message)
}

var fingerprintRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// ParseAllowlist decodes and validates an allowlist document. Unknown fields
// are an error, so a typo cannot silently widen or narrow an entry. An empty
// document is an empty allowlist.
func ParseAllowlist(data []byte) (Allowlist, []ValidationError) {
	var a Allowlist
	if len(bytes.TrimSpace(data)) == 0 {
		return a, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return Allowlist{}, []ValidationError{{
			Code: "invalid_json", Path: AllowlistPath, Field: "",
			Message: fmt.Sprintf("cannot parse allowlist: %v; fix the JSON", err),
		}}
	}
	return a, Validate(a)
}

// Validate checks every entry: a known rule, an exact repo-relative path with
// no glob, a well-formed optional fingerprint, a non-empty reason, and no
// duplicate (rule, path, fingerprint).
func Validate(a Allowlist) []ValidationError {
	var errs []ValidationError
	seen := map[string]int{}
	for i, e := range a.Entries {
		at := fmt.Sprintf("entries[%d]", i)
		add := func(code, field, msg, value string) {
			errs = append(errs, ValidationError{Code: code, Path: at, Field: field, Message: msg, Value: value})
		}
		switch {
		case e.Rule == "":
			add("required", "rule", "rule is required; use the rule id printed with the finding", "")
		case !KnownRule(e.Rule):
			add("unknown_rule", "rule", "no such rule; use the rule id printed with the finding", e.Rule)
		}
		switch {
		case e.Path == "":
			add("required", "path", "path is required: the repo-relative file the finding is in", "")
		case strings.ContainsAny(e.Path, "*?[") || strings.HasSuffix(e.Path, "/"):
			add("path_glob", "path", "path must name one file exactly; globs and directories are not allowed", e.Path)
		case strings.HasPrefix(e.Path, "/") || strings.HasPrefix(e.Path, "./") || strings.Contains(e.Path, ".."):
			add("path_not_relative", "path", "path must be repo-relative, as printed with the finding", e.Path)
		}
		if e.Fingerprint != "" && !fingerprintRE.MatchString(e.Fingerprint) {
			// A malformed fingerprint may be a secret pasted in place of
			// its hash: report a redacted preview, never the value.
			add("invalid_fingerprint", "fingerprint", "fingerprint must be 16 lowercase hex characters, as printed with the finding", preview(e.Fingerprint))
		}
		if strings.TrimSpace(e.Reason) == "" {
			add("required", "reason", "reason is required: say why this value is safe to commit", "")
		}
		key := e.Rule + "\x00" + e.Path + "\x00" + e.Fingerprint
		if j, dup := seen[key]; dup {
			add("duplicate", "", fmt.Sprintf("duplicate of entries[%d]; remove one", j), "")
		} else {
			seen[key] = i
		}
	}
	return errs
}

// Allows reports whether an entry covers f.
func (a Allowlist) Allows(f Finding) bool {
	for _, e := range a.Entries {
		if e.Rule == f.Rule && e.Path == f.Path && (e.Fingerprint == "" || e.Fingerprint == f.Fingerprint) {
			return true
		}
	}
	return false
}

// Filter drops findings the allowlist covers and duplicates (the same rule
// and value at the same place), and sorts the rest by path, line and rule.
func Filter(fs []Finding, a Allowlist) []Finding {
	type key struct {
		path, rule, fp string
		line           int
	}
	seen := map[key]bool{}
	out := []Finding{}
	for _, f := range fs {
		k := key{f.Path, f.Rule, f.Fingerprint, f.Line}
		if seen[k] || a.Allows(f) {
			continue
		}
		seen[k] = true
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Rule < out[j].Rule
	})
	return out
}

// Unused returns the entries that cover none of fs. Over a full scan of the
// tracked files an unused entry is stale: the value it allowed is gone, and
// an entry without a fingerprint would silently allow whatever comes next.
func (a Allowlist) Unused(fs []Finding) []Entry {
	var out []Entry
	for _, e := range a.Entries {
		used := false
		for _, f := range fs {
			if e.Rule == f.Rule && e.Path == f.Path && (e.Fingerprint == "" || e.Fingerprint == f.Fingerprint) {
				used = true
				break
			}
		}
		if !used {
			out = append(out, e)
		}
	}
	return out
}
