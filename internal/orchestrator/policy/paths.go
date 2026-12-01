package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var (
	errNotAbsoluteRoot = errors.New("worktree root is not absolute")
	errOutsideWorktree = errors.New("path is outside the worktree")
	errEmptyPath       = errors.New("path is empty")
	errPathUnresolved  = errors.New("path cannot be resolved safely")
)

// resolveInWorktree returns the slash-separated path of target relative to
// root. Relative targets are taken relative to root. The check is lexical and
// then repeated after resolving symlinks on the deepest existing ancestor, so a
// link that points outside the checkout is refused. The error text names only
// the category of failure, never the raw target.
func resolveInWorktree(root, target string) (string, error) {
	if !filepath.IsAbs(root) {
		return "", errNotAbsoluteRoot
	}
	if target == "" || strings.ContainsRune(target, 0) {
		return "", errEmptyPath
	}
	cleanRoot := filepath.Clean(root)
	full := filepath.Clean(target)
	if !filepath.IsAbs(full) {
		full = filepath.Join(cleanRoot, full)
	}
	rel, err := filepath.Rel(cleanRoot, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errOutsideWorktree
	}

	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		return "", errPathUnresolved
	}
	realPath, err := resolveExisting(full)
	if err != nil {
		return "", errPathUnresolved
	}
	realRel, err := filepath.Rel(realRoot, realPath)
	if err != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
		return "", errOutsideWorktree
	}
	return filepath.ToSlash(rel), nil
}

// resolveExisting resolves symlinks in the longest existing prefix of p and
// reattaches the nonexistent remainder.
func resolveExisting(p string) (string, error) {
	cur := p
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	remainder, err := filepath.Rel(cur, p)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, remainder), nil
}

// hasGitComponent reports whether any path component is .git, case-insensitively.
func hasGitComponent(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

// hasParentComponent reports whether a path-like argument contains a ".."
// component. Patterns such as "./..." are not parent references.
func hasParentComponent(arg string) bool {
	for _, part := range strings.Split(arg, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}
