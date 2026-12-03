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
	errParentReference = errors.New("path contains a parent reference")
	errPathUnresolved  = errors.New("path cannot be resolved safely")
)

// resolvedPath is a slash-separated, worktree-relative path. Alias is the
// name the caller supplied; Target is where the filesystem reaches after
// resolving symlinks. Both must satisfy ownership and protection rules.
type resolvedPath struct {
	Alias  string
	Target string
}

// paths returns the distinct alias and target paths to check.
func (p resolvedPath) paths() []string {
	if p.Alias == p.Target {
		return []string{p.Alias}
	}
	return []string{p.Alias, p.Target}
}

// resolveInWorktree maps target to worktree-relative paths. Any ".." component
// in the raw target is refused before cleaning, so a lexical clean cannot
// change which path the OS opens. Symlinks are resolved on the longest
// existing prefix, and the target must stay inside the resolved checkout. The
// error text names only the category of failure, never the raw target.
func resolveInWorktree(root, target string) (resolvedPath, error) {
	if !filepath.IsAbs(root) {
		return resolvedPath{}, errNotAbsoluteRoot
	}
	if target == "" || strings.ContainsRune(target, 0) {
		return resolvedPath{}, errEmptyPath
	}
	if hasParentComponent(target) {
		return resolvedPath{}, errParentReference
	}
	cleanRoot := filepath.Clean(root)
	full := target
	if !filepath.IsAbs(full) {
		full = filepath.Join(cleanRoot, full)
	}
	full = filepath.Clean(full)
	rel, err := filepath.Rel(cleanRoot, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return resolvedPath{}, errOutsideWorktree
	}

	realRoot, err := filepath.EvalSymlinks(cleanRoot)
	if err != nil {
		return resolvedPath{}, errPathUnresolved
	}
	realPath, err := resolveExisting(full)
	if err != nil {
		return resolvedPath{}, errPathUnresolved
	}
	realRel, err := filepath.Rel(realRoot, realPath)
	if err != nil || realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
		return resolvedPath{}, errOutsideWorktree
	}
	return resolvedPath{Alias: filepath.ToSlash(rel), Target: filepath.ToSlash(realRel)}, nil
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
