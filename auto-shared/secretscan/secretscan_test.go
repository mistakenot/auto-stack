package secretscan

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every secret-shaped input below is assembled at run time from a seeded
// generator and split prefixes, so this file holds no literal a rule would
// match: the test inputs are invented, and the file passes its own scan.

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// fake returns n invented characters from alphabet, deterministic per seed.
func fake(seed uint64, n int, alphabet string) string {
	r := rand.New(rand.NewPCG(seed, 0x5eed))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.IntN(len(alphabet))]
	}
	// Guarantee both letters and digits whatever the draw.
	if n >= 2 && strings.ContainsAny(alphabet, "0123456789") {
		b[0], b[1] = 'Q', '7'
	}
	return string(b)
}

func j(parts ...string) string { return strings.Join(parts, "") }

// fakeSecrets maps each line rule to an invented line it must flag.
func fakeSecrets() map[string]string {
	upper := "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	return map[string]string{
		"github-token":              j(`token := "gh`, "p_", fake(1, 36, alnum), `"`),
		"github-fine-grained-token": j("GH=github", "_pat_", fake(2, 22, alnum), "_", fake(3, 59, alnum)),
		"credential-url":            j("remote: https://deploy:", fake(4, 24, alnum), "@git.example.invalid/o/r.git"),
		"token-url":                 j("url = https://", fake(5, 40, alnum), "@git.example.invalid/o/r"),
		"aws-access-key-id":         j("aws_access_key_id = AK", "IA", fake(6, 16, upper)),
		"aws-secret-access-key":     j("aws_secret_access_key = ", fake(7, 40, alnum+"/+")),
		"gcp-api-key":               j(`"key": "AI`, "za", fake(8, 35, alnum), `"`),
		"anthropic-api-key":         j("ANTHROPIC_API_KEY=sk-", "ant-", "api03-", fake(9, 80, alnum)),
		"openai-api-key":            j("OPENAI_API_KEY=sk-", "proj-", fake(10, 48, alnum)),
		"slack-token":               j("SLACK=xo", "xb-", fake(11, 40, alnum)),
		"private-key":               j("-----BEGIN ", "OPENSSH PRIVATE", " KEY-----"),
		"bearer-token":              j(`-H "Authorization: Bea`, "rer ", fake(12, 40, alnum), `"`),
		"basic-auth":                j("Authorization: Basic ", fake(13, 32, alnum)),
		"generic-secret-assignment": j(`client_secret: "`, fake(14, 32, alnum), `"`),
	}
}

func rulesOf(fs []Finding) []string {
	var ids []string
	for _, f := range fs {
		ids = append(ids, f.Rule)
	}
	return ids
}

func TestEveryRuleHasAPositiveCase(t *testing.T) {
	cases := fakeSecrets()
	for _, r := range Rules() {
		if _, ok := cases[r.ID]; !ok {
			t.Errorf("rule %s has no invented positive case in fakeSecrets", r.ID)
		}
	}
}

func TestRulesFlagInventedSecrets(t *testing.T) {
	for rule, line := range fakeSecrets() {
		t.Run(rule, func(t *testing.T) {
			got := ScanLine("f.txt", 7, line)
			if !slices.Contains(rulesOf(got), rule) {
				t.Fatalf("rule %s did not flag its invented case; got %v", rule, rulesOf(got))
			}
			for _, f := range got {
				if f.Path != "f.txt" || f.Line != 7 || f.Description == "" {
					t.Errorf("finding lacks location or description: %+v", f)
				}
			}
		})
	}
}

func TestFindingsNeverCarryTheSecret(t *testing.T) {
	for rule, line := range fakeSecrets() {
		got := ScanLine("f.txt", 1, line)
		out, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range got {
			if strings.Count(f.Preview, "") > 6 {
				t.Errorf("%s: preview %q shows more than 4 characters", rule, f.Preview)
			}
		}
		// The longest generated run in the line must not appear in output.
		for _, word := range strings.FieldsFunc(line, func(r rune) bool { return !strings.ContainsRune(alnum, r) }) {
			if len(word) >= 16 && strings.Contains(string(out), word) {
				t.Errorf("%s: findings JSON contains the secret value", rule)
			}
		}
	}
}

func TestRulesStayQuietOnPlaceholders(t *testing.T) {
	quiet := []string{
		"https://user:token@github.com/o/r",
		"https://user:pass@github.com/o/r",
		"https://x-access-token:ghp_SECRET@github.com/org/repo.git",
		"https://deploy:${GITHUB_TOKEN}@github.com/o/r.git",
		"ssh://git@github.com/o/r.git",
		"git@github.com:o/r.git",
		"https://example.com/path?x=1",
		`Authorization: Bearer $TOKEN`,
		`Authorization: Bearer <token>`,
		`Authorization: Bearer ${{ secrets.GITHUB_TOKEN }}`,
		`token: ${{ secrets.GITHUB_TOKEN }}`,
		`password = "changeme"`,
		`api_key: "xxxxxxxxxxxxxxxxxxxxxxxxxxxx"`,
		`secret := "REDACTED-REDACTED-REDACTED"`,
		`tokenCount := countTokens(sessionMessages)`,
		`aws_access_key_id = AKIAIOSFODNN7EXAMPLE`,
		"-----BEGIN PUBLIC KEY-----",
		"-----BEGIN CERTIFICATE-----",
		`ghp_ prefixes classic GitHub tokens`,
		`sk-learn is not a key`,
		`commit_hash: "0123456789abcdef0123456789abcdef01234567"`,
	}
	for _, line := range quiet {
		if got := ScanLine("f.go", 1, line); len(got) > 0 {
			t.Errorf("flagged placeholder %q: %v", line, rulesOf(got))
		}
	}
}

func TestScanName(t *testing.T) {
	flag := map[string]string{
		".env":                "env-file",
		"svc/.env.production": "env-file",
		"keys/id_ed25519":     "ssh-private-key-file",
		"certs/client.p12":    "keystore-file",
		"android/release.jks": "keystore-file",
	}
	for name, rule := range flag {
		if got := rulesOf(ScanName(name)); !slices.Contains(got, rule) {
			t.Errorf("ScanName(%q) = %v, want %s", name, got, rule)
		}
	}
	for _, name := range []string{".env.example", "keys/id_ed25519.pub", "envfile.go", "docs/env.md"} {
		if got := ScanName(name); len(got) > 0 {
			t.Errorf("ScanName(%q) flagged %v", name, rulesOf(got))
		}
	}
}

func TestScanDiff(t *testing.T) {
	token := j("gh", "p_", fake(21, 36, alnum))
	key := j("-----BEGIN ", "RSA PRIVATE", " KEY-----")
	diff := strings.Join([]string{
		"diff --git a/app/config.go b/app/config.go",
		"index 1111111..2222222 100644",
		"--- a/app/config.go",
		"+++ b/app/config.go",
		"@@ -3,0 +4,2 @@ package app",
		"+// a harmless line",
		`+var token = "` + token + `"`,
		"@@ -10 +12 @@ func x() {",
		`-var old = "` + token + `"`, // removed: never flagged
		"+var replaced = 1",
		"diff --git a/old.txt b/old.txt",
		"deleted file mode 100644",
		"--- a/old.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-" + key,
		`diff --git "a/dir/we\tird.pem" "b/dir/we\tird.pem"`,
		"new file mode 100644",
		"--- /dev/null",
		`+++ "b/dir/we\tird.pem"`,
		"@@ -0,0 +1,3 @@",
		"+" + key,
		"+++ not a header: an added line that starts with two plus signs",
		"+tail",
		"\\ No newline at end of file",
		"diff --git a/local.env b/svc/.env",
		"similarity index 100%",
		"rename from local.env",
		"rename to svc/.env",
		"diff --git a/some dir/id_rsa b/some dir/id_rsa",
		"new file mode 100644",
		"--- /dev/null",
		"+++ b/some dir/id_rsa\t",
		"@@ -0,0 +1 @@",
		"+ordinary text",
		"diff --git a/store.p12 b/store.p12",
		"new file mode 100644",
		"Binary files /dev/null and b/store.p12 differ",
		"",
	}, "\n")
	got, err := ScanDiff(strings.NewReader(diff))
	if err != nil {
		t.Fatal(err)
	}
	got = Filter(got, Allowlist{})
	var where []string
	for _, f := range got {
		where = append(where, f.Path+":"+strconv.Itoa(f.Line)+":"+f.Rule)
	}
	want := []string{
		"app/config.go:5:github-token",
		"dir/we\tird.pem:1:private-key",
		"some dir/id_rsa:0:ssh-private-key-file",
		"store.p12:0:keystore-file",
		"svc/.env:0:env-file",
	}
	if !slices.Equal(where, want) {
		t.Fatalf("findings\n got %q\nwant %q", where, want)
	}
}

func TestScanDiffRejectsBadHunk(t *testing.T) {
	_, err := ScanDiff(strings.NewReader("+++ b/x\n@@ garbage @@\n"))
	if err == nil {
		t.Fatal("want an error for a malformed hunk header")
	}
}

func TestScanText(t *testing.T) {
	text := "line one\r\nline two\n" + fakeSecrets()["slack-token"] + "\n"
	got, err := ScanText("msg", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Line != 3 || got[0].Rule != "slack-token" {
		t.Fatalf("got %+v", got)
	}
}

func TestAllowlistValidate(t *testing.T) {
	doc := `{"entries": [
		{"rule": "github-token", "path": "a/b_test.go", "fingerprint": "0123456789abcdef", "reason": "invented"},
		{"rule": "", "path": "", "reason": " "},
		{"rule": "no-such-rule", "path": "testdata/*", "fingerprint": "XYZ", "reason": "r"},
		{"rule": "env-file", "path": "../x", "reason": "r"},
		{"rule": "github-token", "path": "a/b_test.go", "fingerprint": "0123456789abcdef", "reason": "again"}
	]}`
	_, errs := ParseAllowlist([]byte(doc))
	var got []string
	for _, e := range errs {
		got = append(got, e.Path+"."+e.Field+":"+e.Code)
		if e.Message == "" {
			t.Errorf("error without a message: %+v", e)
		}
	}
	want := []string{
		"entries[1].rule:required", "entries[1].path:required", "entries[1].reason:required",
		"entries[2].rule:unknown_rule", "entries[2].path:path_glob", "entries[2].fingerprint:invalid_fingerprint",
		"entries[3].path:path_not_relative",
		"entries[4].:duplicate",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("validation errors\n got %q\nwant %q", got, want)
	}

	// A secret pasted into the fingerprint field is never echoed back.
	pasted := j("gh", "p_", fake(41, 36, alnum))
	_, errs = ParseAllowlist([]byte(`{"entries": [{"rule": "github-token", "path": "x", "fingerprint": "` + pasted + `", "reason": "r"}]}`))
	if len(errs) != 1 || errs[0].Code != "invalid_fingerprint" || strings.Contains(errs[0].Value+errs[0].Error(), pasted[4:]) {
		t.Errorf("pasted secret in fingerprint: got %+v, want one redacted invalid_fingerprint error", errs)
	}

	if _, errs := ParseAllowlist([]byte(`{"entries": [{"rule": "github-token", "path": "x", "reason": "r", "paths": "y"}]}`)); len(errs) != 1 || errs[0].Code != "invalid_json" {
		t.Errorf("unknown field: got %+v, want one invalid_json error", errs)
	}
	if a, errs := ParseAllowlist(nil); len(errs) != 0 || len(a.Entries) != 0 {
		t.Errorf("empty allowlist: got %+v %+v", a, errs)
	}
}

func TestFilterAllowsByFingerprintAndDedupes(t *testing.T) {
	a := Finding{Path: "x.go", Line: 2, Rule: "github-token", Fingerprint: Fingerprint("one")}
	b := Finding{Path: "x.go", Line: 3, Rule: "github-token", Fingerprint: Fingerprint("two")}
	c := Finding{Path: "y.go", Line: 1, Rule: "bearer-token", Fingerprint: Fingerprint("three")}
	allow := Allowlist{Entries: []Entry{
		{Rule: "github-token", Path: "x.go", Fingerprint: Fingerprint("one"), Reason: "invented"},
		{Rule: "bearer-token", Path: "y.go", Reason: "invented, any value in this file"},
	}}
	got := Filter([]Finding{b, a, c, b}, allow)
	if len(got) != 1 || got[0] != b {
		t.Fatalf("got %+v, want only the unallowed finding once", got)
	}
}

func TestRepoAllowlistIsValid(t *testing.T) {
	// The committed allowlist must parse and validate; the scanner treats an
	// invalid one as an error, which would block every commit.
	data := readRepoFile(t, AllowlistPath)
	if _, errs := ParseAllowlist(data); len(errs) > 0 {
		t.Fatalf("%s is invalid: %+v", AllowlistPath, errs)
	}
}

func TestUnusedEntriesAreStale(t *testing.T) {
	f := Finding{Path: "x.go", Line: 2, Rule: "github-token", Fingerprint: Fingerprint("one")}
	allow := Allowlist{Entries: []Entry{
		{Rule: "github-token", Path: "x.go", Fingerprint: Fingerprint("one"), Reason: "used"},
		{Rule: "github-token", Path: "x.go", Fingerprint: Fingerprint("gone"), Reason: "value removed"},
		{Rule: "bearer-token", Path: "x.go", Reason: "rule never fires here"},
	}}
	got := allow.Unused([]Finding{f})
	if len(got) != 2 || got[0].Reason != "value removed" || got[1].Reason != "rule never fires here" {
		t.Fatalf("Unused = %+v", got)
	}
}
