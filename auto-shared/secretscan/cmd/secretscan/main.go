// Command secretscan refuses secrets before they are committed. It is the
// scanner behind `make secret-scan` (the pre-commit pipeline); run it through
// scripts/secret-scan.sh, which builds it with nothing but Go.
//
//	secretscan staged             scan the staged diff (added lines and file names)
//	secretscan tracked            scan every tracked file in the working tree
//	secretscan files PATH...      scan files; "-" reads stdin (name it with --name)
//	secretscan rules              list the rules
//
// Output is text by default, because its reader is whoever is committing;
// --format json prints {"findings": [...]} on stdout. Exit status is 0 when
// clean, 1 when there are findings (or, for tracked, stale allowlist
// entries), 2 on a usage or git error. A finding never
// prints the secret itself: only a short preview and a fingerprint.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mistakenot/auto-shared/secretscan"
)

const (
	exitClean    = 0
	exitFindings = 1
	exitError    = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

const usage = `usage: secretscan <staged|tracked|files|rules> [--format text|json] [args]

  staged             scan the staged diff: added lines and added file names
  tracked            scan every tracked file in the working tree
  files PATH...      scan the named files; "-" reads stdin (see --name)
  rules              list the rules

Allowlist: ` + secretscan.AllowlistPath + ` (staged reads the staged copy).
`

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitError
	}
	cmd := args[0]
	fs := flag.NewFlagSet("secretscan "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	format := fs.String("format", "text", "output format: text or json")
	name := fs.String("name", "stdin", `file name to report for "-" (files only)`)
	if err := fs.Parse(args[1:]); err != nil {
		return exitError
	}
	if *format != "text" && *format != "json" {
		fmt.Fprintf(stderr, "secretscan: --format must be text or json, got %q\n", *format)
		return exitError
	}

	var (
		findings []secretscan.Finding
		allow    secretscan.Allowlist
		err      error
	)
	switch cmd {
	case "rules":
		return listRules(stdout, *format)
	case "staged":
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "secretscan staged: takes no arguments")
			return exitError
		}
		findings, err = scanStaged()
		if err == nil {
			allow, err = loadAllowlist(true)
		}
	case "tracked":
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "secretscan tracked: takes no arguments")
			return exitError
		}
		findings, err = scanTracked()
		if err == nil {
			allow, err = loadAllowlist(false)
		}
	case "files":
		if fs.NArg() == 0 {
			fmt.Fprintln(stderr, `secretscan files: name at least one file, or "-" for stdin`)
			return exitError
		}
		findings, err = scanFiles(fs.Args(), stdin, *name)
		if err == nil {
			allow, err = loadAllowlist(false)
		}
	default:
		fmt.Fprintf(stderr, "secretscan: unknown command %q\n\n%s", cmd, usage)
		return exitError
	}
	if err != nil {
		fmt.Fprintf(stderr, "secretscan %s: %v\n", cmd, err)
		return exitError
	}

	// Over every tracked file, an entry that allows nothing is stale.
	var stale []secretscan.Entry
	if cmd == "tracked" {
		stale = allow.Unused(findings)
	}
	findings = secretscan.Filter(findings, allow)
	if *format == "json" {
		payload := report{Findings: findings}
		if cmd == "tracked" {
			payload.Stale = append([]secretscan.Entry{}, stale...)
		}
		if err := writeJSON(stdout, payload); err != nil {
			fmt.Fprintf(stderr, "secretscan %s: write output: %v\n", cmd, err)
			return exitError
		}
	} else {
		printText(stdout, cmd, findings)
	}
	if len(stale) > 0 {
		fmt.Fprintf(stderr, "secret-scan: %d stale allowlist entr(ies) in %s match nothing in the tracked files; remove them:\n", len(stale), secretscan.AllowlistPath)
		for _, e := range stale {
			fmt.Fprintf(stderr, "  rule %s, path %s, fingerprint %q\n", e.Rule, e.Path, e.Fingerprint)
		}
	}
	if len(findings) > 0 || len(stale) > 0 {
		return exitFindings
	}
	return exitClean
}

// report is the JSON output of a scan. Stale is set only by tracked.
type report struct {
	Findings []secretscan.Finding `json:"findings"`
	Stale    []secretscan.Entry   `json:"stale_allowlist_entries,omitempty"`
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printText(w io.Writer, cmd string, findings []secretscan.Finding) {
	if len(findings) == 0 {
		fmt.Fprintf(w, "secret-scan: %s — no secrets found\n", cmd)
		return
	}
	fmt.Fprintf(w, "secret-scan: %d possible secret(s) found — commit refused\n", len(findings))
	for _, f := range findings {
		where := f.Path
		if f.Line > 0 {
			where = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		fmt.Fprintf(w, "  %s: [%s] %s (value %s, fingerprint %s)\n", where, f.Rule, f.Description, f.Preview, f.Fingerprint)
	}
	fmt.Fprintf(w, `
To fix:
  - Remove the value from the change (edit the file, then git add it again), or
    unstage the file with: git restore --staged <path>
  - Reference it instead: read it from the environment or a gitignored file.
  - If it is a real credential, treat it as leaked: rotate it.
  - If it is not a secret (an invented test value, a documented example), add an
    entry to %s, which is reviewed like code:
      {"rule": "<rule>", "path": "<path>", "fingerprint": "<fingerprint>", "reason": "<why it is safe>"}
    In tests, prefer building fake tokens from fragments so no rule matches.
`, secretscan.AllowlistPath)
}

func listRules(w io.Writer, format string) int {
	type ruleOut struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		Description string `json:"description"`
	}
	var rules []ruleOut
	for _, r := range secretscan.Rules() {
		rules = append(rules, ruleOut{r.ID, "line", r.Description})
	}
	for _, r := range secretscan.FileRules() {
		rules = append(rules, ruleOut{r.ID, "file", r.Description})
	}
	if format == "json" {
		if err := writeJSON(w, struct {
			Rules []ruleOut `json:"rules"`
		}{rules}); err != nil {
			return exitError
		}
		return exitClean
	}
	for _, r := range rules {
		fmt.Fprintf(w, "%-28s %-4s %s\n", r.ID, r.Kind, r.Description)
	}
	return exitClean
}

// git runs git in the current directory with the inherited environment. In a
// hook that environment carries GIT_DIR and GIT_INDEX_FILE, and they must be
// kept: `git commit <paths>` and `git commit -a` stage into a temporary index
// named only by GIT_INDEX_FILE, and that index is what is being committed.
func git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func scanStaged() ([]secretscan.Finding, error) {
	out, err := git(secretscan.DiffArgs...)
	if err != nil {
		return nil, err
	}
	return secretscan.ScanDiff(bytes.NewReader(out))
}

func repoRoot() (string, error) {
	out, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// tryRepoRoot is repoRoot for callers that work outside a repository too.
func tryRepoRoot() (string, bool) {
	root, err := repoRoot()
	return root, err == nil
}

func scanTracked() ([]secretscan.Finding, error) {
	root, err := repoRoot()
	if err != nil {
		return nil, err
	}
	out, err := git("-C", root, "ls-files", "-z", "--cached")
	if err != nil {
		return nil, err
	}
	var findings []secretscan.Finding
	for rel := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		findings = append(findings, secretscan.ScanName(rel)...)
		fs, err := scanPath(filepath.Join(root, rel), rel)
		if err != nil {
			return findings, err
		}
		findings = append(findings, fs...)
	}
	return findings, nil
}

func scanFiles(paths []string, stdin io.Reader, stdinName string) ([]secretscan.Finding, error) {
	var findings []secretscan.Finding
	for _, p := range paths {
		if p == "-" {
			fs, err := secretscan.ScanText(stdinName, stdin)
			if err != nil {
				return findings, err
			}
			findings = append(findings, fs...)
			continue
		}
		findings = append(findings, secretscan.ScanName(filepath.ToSlash(p))...)
		fs, err := scanPath(p, filepath.ToSlash(p))
		if err != nil {
			return findings, err
		}
		findings = append(findings, fs...)
	}
	return findings, nil
}

// scanPath scans one regular file's text. Symlinks, directories (submodules),
// deleted files and binary files (a NUL byte in the first 8 KiB) are skipped.
func scanPath(abs, rel string) ([]secretscan.Finding, error) {
	info, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(data[:min(len(data), 8192)], 0) >= 0 {
		return nil, nil
	}
	return secretscan.ScanText(rel, bytes.NewReader(data))
}

// loadAllowlist reads the allowlist: from the index when scanning the staged
// diff, so an unstaged edit to it cannot let a commit through, otherwise from
// the working tree. A missing allowlist is an empty one; an invalid one is an
// error, so a broken entry never silently allows or refuses anything.
func loadAllowlist(fromIndex bool) (secretscan.Allowlist, error) {
	var (
		data []byte
		err  error
	)
	if fromIndex {
		// ls-files names the allowlist only when it is in the index.
		listed, lerr := git("ls-files", "--cached", "--full-name", "--", ":/"+secretscan.AllowlistPath)
		if lerr != nil {
			return secretscan.Allowlist{}, lerr
		}
		if strings.TrimSpace(string(listed)) == "" {
			return secretscan.Allowlist{}, nil
		}
		data, err = git("show", ":"+secretscan.AllowlistPath)
	} else {
		root, inRepo := tryRepoRoot()
		if !inRepo {
			// Scanning files outside a repo: no allowlist applies.
			return secretscan.Allowlist{}, nil
		}
		data, err = os.ReadFile(filepath.Join(root, secretscan.AllowlistPath))
		if errors.Is(err, os.ErrNotExist) {
			return secretscan.Allowlist{}, nil
		}
	}
	if err != nil {
		return secretscan.Allowlist{}, err
	}
	a, verrs := secretscan.ParseAllowlist(data)
	if len(verrs) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "invalid allowlist %s:", secretscan.AllowlistPath)
		for _, e := range verrs {
			fmt.Fprintf(&b, "\n  [%s] %s", e.Code, e.Error())
			if e.Value != "" {
				fmt.Fprintf(&b, " (got %q)", e.Value)
			}
		}
		b.WriteString("\nfix the entries above; every entry needs rule, path and reason")
		return secretscan.Allowlist{}, errors.New(b.String())
	}
	return a, nil
}
