package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/mistakenot/auto-watch/internal/model"
)

// maxSymlinks bounds how many symlinks one writable folder may go through, so
// a loop is an error rather than a hang. It is the kernel's own limit.
const maxSymlinks = 40

// validateReadonly validates a TaskDef's readonly and writable fields. path is
// the TaskDef's own path. Whether a writable folder exists is not checked: a
// config must stay valid on a Host where the folder is not there yet.
func validateReadonly(repoRoot, path string, def *model.TaskDef) []model.ValidationError {
	errs := []model.ValidationError{}
	if def.Readonly && def.Type == "bash" {
		errs = append(errs, model.ValidationError{
			Code:    "readonly_requires_claude",
			Path:    path + ".readonly",
			Field:   "readonly",
			Message: "readonly is only for claude tasks; remove readonly, or make this a claude task",
			Value:   def.Readonly,
		})
	}
	if !def.Readonly && len(def.Writable) > 0 {
		message := "writable is only valid on a readonly task; set readonly to true, or remove writable"
		if def.Type == "bash" {
			message = "writable is only valid on a readonly claude task; remove writable (bash tasks can write anywhere in the repo)"
		}
		errs = append(errs, model.ValidationError{
			Code:    "writable_requires_readonly",
			Path:    path + ".writable",
			Field:   "writable",
			Message: message,
			Value:   def.Writable,
		})
	}
	for i, folder := range def.Writable {
		code, message := "invalid_writable", checkWritable(repoRoot, folder)
		if message == "" && slices.Contains(def.Writable[:i], folder) {
			code, message = "duplicate_writable", fmt.Sprintf("writable folder %q is listed more than once; remove the repeat", folder)
		}
		if message == "" {
			continue
		}
		errs = append(errs, model.ValidationError{
			Code:    code,
			Path:    fmt.Sprintf("%s.writable[%d]", path, i),
			Field:   "writable",
			Message: message,
			Value:   folder,
		})
	}
	return errs
}

// checkWritable returns what is wrong with one writable folder and how to fix
// it, or "" when it is acceptable. The message names the folder because the
// daemon and task create show the message without the value.
func checkWritable(repoRoot, folder string) string {
	const example = "a folder relative to the repo root, e.g. .beads"
	if strings.TrimSpace(folder) == "" {
		return "writable folder is empty; use " + example
	}
	if filepath.IsAbs(folder) {
		return fmt.Sprintf("writable folder %q is absolute; use %s", folder, example)
	}
	if strings.ContainsAny(folder, `*?[]{}\`) {
		return fmt.Sprintf("writable folder %q contains a glob character; list each folder by its full name", folder)
	}
	if normal := NormalizeWritable(folder); normal != folder {
		return fmt.Sprintf("writable folder %q is not normalised; write it as %q", folder, normal)
	}
	root, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return fmt.Sprintf("writable folder %q cannot be checked: resolve the repo root: %v", folder, err)
	}
	resolved, err := resolveInside(root, folder)
	if err != nil {
		return fmt.Sprintf("writable folder %q cannot be resolved (%v); fix the path or remove it", folder, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Sprintf("writable folder %q is outside the repo (it resolves to %s); use %s", folder, resolved, example)
	}
	if rel == "." {
		return fmt.Sprintf("writable folder %q is the repo root, which would make the whole repo writable; list the folders inside it that the task writes to", folder)
	}
	if slices.Contains(strings.Split(rel, "/"), ".git") {
		return fmt.Sprintf("writable folder %q is in .git, which always stays read-only; remove it", folder)
	}
	return ""
}

// NormalizeWritable returns the one accepted spelling of a writable folder:
// trimmed, with no "./", inner ".." or trailing slash. An empty value stays
// empty rather than becoming ".", the repo root.
func NormalizeWritable(folder string) string {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return ""
	}
	return filepath.Clean(folder)
}

// resolveInside resolves every symlink on the way from root (itself already
// resolved) to rel. Unlike filepath.EvalSymlinks it accepts a path that does
// not exist, including the target of a dangling symlink: the part that is
// missing is taken as written.
func resolveInside(root, rel string) (string, error) {
	current := root
	pending := strings.Split(rel, "/")
	links := 0
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, name)
		info, err := os.Lstat(next)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				return "", err
			}
			current = next
			continue
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			current = next
			continue
		}
		if links++; links > maxSymlinks {
			return "", errors.New("too many symlinks")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			current = "/"
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return current, nil
}
