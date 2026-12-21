// Package secretscan finds secrets in text before it is committed: GitHub
// tokens, credential-bearing URLs, cloud access keys, private key blocks,
// bearer tokens and high-entropy secret assignments. It is stdlib-only so the
// pre-commit hook can build it with nothing but Go, and its rules are plain
// Go so the rule file itself never has to hold a real secret: every rule is a
// pattern, and every test input is assembled from invented fragments.
//
// The scanner reports where a secret is (path, line, rule) and a fingerprint
// of the matched value, never the value itself, so a finding printed into a
// Session transcript does not leak the secret a second time.
package secretscan

import (
	"math"
	"path"
	"regexp"
	"strings"
)

// Rule is one kind of secret the scanner looks for in a line of text.
type Rule struct {
	// ID is the stable, kebab-case name used in findings and allowlist entries.
	ID string
	// Description says what the rule found, in a few words.
	Description string
	// re matches the secret. When it has a capture group named "secret", that
	// group is the value reported and fingerprinted; otherwise the whole match.
	re *regexp.Regexp
	// keywords, when set, are lowercase substrings one of which must be in
	// the lowercased line before the regexp runs: a cheap prefilter that
	// keeps a scan of a large diff to well under a second.
	keywords []string
	// fallback rules report only values no earlier rule already matched, so
	// a known token assigned to a "token" key is one finding, not two.
	fallback bool
	// check, when set, filters candidate matches (placeholder and entropy
	// checks) so a rule can match loosely and still stay quiet on examples.
	check func(value string) bool
}

// FileRule flags a staged file by its name alone, whatever it holds.
type FileRule struct {
	ID          string
	Description string
	match       func(name string) bool
}

// Rules returns the line rules in a stable order.
func Rules() []Rule { return lineRules }

// FileRules returns the file-name rules in a stable order.
func FileRules() []FileRule { return fileRules }

// KnownRule reports whether id names a line rule or a file rule.
func KnownRule(id string) bool {
	for _, r := range lineRules {
		if r.ID == id {
			return true
		}
	}
	for _, r := range fileRules {
		if r.ID == id {
			return true
		}
	}
	return false
}

var lineRules = []Rule{
	{
		ID:          "github-token",
		keywords:    []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"},
		Description: "GitHub token (classic: ghp_, gho_, ghu_, ghs_, ghr_)",
		re:          regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,255}\b`),
	},
	{
		ID:          "github-fine-grained-token",
		keywords:    []string{"github_pat_"},
		Description: "GitHub fine-grained personal access token (github_pat_)",
		re:          regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,255}\b`),
	},
	{
		ID:          "credential-url",
		keywords:    []string{"://"},
		Description: "URL with credentials in its userinfo (scheme://user:secret@host)",
		re: regexp.MustCompile(
			`\b[A-Za-z][A-Za-z0-9+.\-]*://(?P<secret>[^\s/?#@:'"<>{}$]*:[^\s/?#@'"]+)@[A-Za-z0-9\[]`),
		check: func(v string) bool {
			// A placeholder (user:token, user:pass, x-access-token:ghp_SECRET)
			// shows the shape of a credential-bearing URL; a password that
			// reads as generated key material is the real thing.
			_, pass, _ := strings.Cut(v, ":")
			return len(pass) >= 8 && !isPlaceholder(pass) && looksRandom(pass, 3.0)
		},
	},
	{
		ID:          "token-url",
		keywords:    []string{"://"},
		Description: "URL with a token as its userinfo (scheme://token@host)",
		re: regexp.MustCompile(
			`\b(?:https?|git|ssh|ftp|s3|wss?)://(?P<secret>[A-Za-z0-9_\-.~]{20,})@[A-Za-z0-9\[]`),
		check: func(v string) bool { return !isPlaceholder(v) && looksRandom(v, 3.0) },
	},
	{
		ID:          "aws-access-key-id",
		keywords:    []string{"akia", "asia", "abia", "acca"},
		Description: "AWS access key id (AKIA/ASIA/ABIA/ACCA)",
		re:          regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[A-Z2-7]{16}\b`),
		check:       func(v string) bool { return !isPlaceholder(v[4:]) && looksRandom(v[4:], 2.5) },
	},
	{
		ID:          "aws-secret-access-key",
		keywords:    []string{"secret"},
		Description: "AWS secret access key assignment",
		re: regexp.MustCompile(
			`(?i)aws_?secret_?access_?key["']?\s*(?:=|:=|:|=>)\s*["']?(?P<secret>[A-Za-z0-9/+=]{40})\b`),
		check: func(v string) bool { return !isPlaceholder(v) && looksRandom(v, 3.5) },
	},
	{
		ID:          "gcp-api-key",
		keywords:    []string{"aiza"},
		Description: "Google Cloud API key (AIza)",
		re:          regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{35}\b`),
		check:       func(v string) bool { return looksRandom(v[4:], 3.0) },
	},
	{
		ID:          "anthropic-api-key",
		keywords:    []string{"sk-ant-"},
		Description: "Anthropic API key (sk-ant-)",
		re:          regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_\-]{32,}`),
		check:       func(v string) bool { return looksRandom(v[7:], 3.0) },
	},
	{
		ID:          "openai-api-key",
		keywords:    []string{"sk-"},
		Description: "OpenAI API key (sk-, sk-proj-)",
		re:          regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_\-]{32,}`),
		check: func(v string) bool {
			return !strings.HasPrefix(v, "sk-ant-") && looksRandom(v[3:], 3.0)
		},
	},
	{
		ID:          "slack-token",
		keywords:    []string{"xox"},
		Description: "Slack token (xoxb-, xoxp-, ...)",
		re:          regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9\-]{20,}`),
		check:       func(v string) bool { return looksRandom(v[5:], 3.0) },
	},
	{
		ID:          "private-key",
		keywords:    []string{"private key"},
		Description: "private key block",
		re: regexp.MustCompile(
			`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`),
	},
	{
		ID:          "bearer-token",
		keywords:    []string{"bearer"},
		Description: "bearer token in an Authorization value",
		re:          regexp.MustCompile(`(?i)\bbearer\s+(?P<secret>[A-Za-z0-9\-._~+/]{20,}=*)`),
		check:       func(v string) bool { return !isPlaceholder(v) && looksRandom(v, 3.5) },
	},
	{
		ID:          "basic-auth",
		keywords:    []string{"basic"},
		Description: "basic-auth credentials in an Authorization value",
		re:          regexp.MustCompile(`(?i)\bauthorization:\s*basic\s+(?P<secret>[A-Za-z0-9+/]{16,}={0,2})`),
		check:       func(v string) bool { return !isPlaceholder(v) && looksRandom(v, 3.0) },
	},
	{
		ID:          "generic-secret-assignment",
		fallback:    true,
		keywords:    []string{"secret", "token", "passw", "key", "credential"},
		Description: "high-entropy value assigned to a secret-named key",
		re: regexp.MustCompile(
			`(?i)[A-Za-z0-9_.\-]*(?:secret|token|passw(?:or)?d|api[_\-]?key|access[_\-]?key|auth[_\-]?key|credential)[A-Za-z0-9_.\-]*["'` +
				"`" + `]?\s*(?:=|:=|:|=>)\s*["'` + "`" + `]?(?P<secret>[A-Za-z0-9+/=_\-.~]{20,})`),
		check: func(v string) bool { return !isPlaceholder(v) && looksRandom(v, 3.7) },
	},
}

var fileRules = []FileRule{
	{
		ID:          "env-file",
		Description: "dotenv file (.env, .env.local, ...); commit a .env.example instead",
		match: func(name string) bool {
			if name != ".env" && !strings.HasPrefix(name, ".env.") {
				return false
			}
			switch strings.TrimPrefix(name, ".env.") {
			case "example", "sample", "template", "dist":
				return false
			}
			return true
		},
	},
	{
		ID:          "ssh-private-key-file",
		Description: "SSH private key file (id_rsa, id_ed25519, ...)",
		match: func(name string) bool {
			switch name {
			case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "id_ecdsa_sk", "id_ed25519_sk":
				return true
			}
			return false
		},
	},
	{
		ID:          "keystore-file",
		Description: "key store file (.p12, .pfx, .jks, .keystore)",
		match: func(name string) bool {
			switch strings.ToLower(path.Ext(name)) {
			case ".p12", ".pfx", ".jks", ".keystore":
				return true
			}
			return false
		},
	},
}

// isPlaceholder reports whether v is an obvious stand-in rather than a value:
// a variable or template reference, a redaction marker, or a run of one
// repeated character.
func isPlaceholder(v string) bool {
	if v == "" {
		return true
	}
	switch v[0] {
	case '$', '<', '{', '%', '*', '[', '(':
		return true
	}
	lower := strings.ToLower(v)
	for _, w := range []string{
		"redacted", "example", "placeholder", "changeme", "your_", "your-", "xxxx",
		"dummy", "fake", "sample", "secret_here", "token_here", "password",
	} {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return len(strings.Trim(v, v[:1])) == 0
}

// looksRandom reports whether v reads like generated key material rather than
// a word or identifier: Shannon entropy of at least minBits per character and
// both letters and digits present.
func looksRandom(v string, minBits float64) bool {
	var letters, digits bool
	for _, c := range v {
		switch {
		case c >= '0' && c <= '9':
			digits = true
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			letters = true
		}
	}
	if !letters || !digits {
		return false
	}
	return entropy(v) >= minBits
}

// entropy is the Shannon entropy of s in bits per character.
func entropy(s string) float64 {
	if s == "" {
		return 0
	}
	counts := map[rune]int{}
	n := 0
	for _, c := range s {
		counts[c]++
		n++
	}
	var h float64
	for _, k := range counts {
		p := float64(k) / float64(n)
		h -= p * math.Log2(p)
	}
	return h
}
