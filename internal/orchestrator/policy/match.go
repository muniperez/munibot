package policy

import (
	"path"
	"slices"
	"strings"
)

// BuiltinProtectedDirs returns the built-in protected CI directories
// (slash-separated, lower-case, no trailing "/").
func BuiltinProtectedDirs() []string { return slices.Clone(protectedDirs) }

// BuiltinProtectedFileNames returns the built-in protected CI file names
// (lower-case). They are protected at any depth.
func BuiltinProtectedFileNames() []string {
	names := make([]string, 0, len(protectedFiles))
	for name := range protectedFiles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// IsProtected reports whether the repo-relative path rel is built-in CI
// configuration or matches a project protected pattern, using the same rules
// as write permission checks.
func IsProtected(rel string, projectPatterns []string) bool { return isProtected(rel, projectPatterns) }

// MatchesPattern reports whether rel matches any pattern using the
// ProjectPolicy pattern rules (case-insensitive).
func MatchesPattern(rel string, patterns []string) bool { return permitted(rel, patterns) }

// SubtreeMayMatch reports whether pattern (ProjectPolicy rules) can match dir
// itself or any path inside the subtree dir, comparing case-insensitively.
// Glob components follow path.Match, so "*" never crosses "/".
func SubtreeMayMatch(dir, pattern string) bool {
	dir = strings.ToLower(strings.Trim(dir, "/"))
	pattern = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(pattern), "./"))
	if pattern == "" {
		return false
	}
	subtree := false
	if p, ok := strings.CutSuffix(pattern, "/**"); ok {
		pattern, subtree = p, true
	} else if p, ok := strings.CutSuffix(pattern, "/"); ok {
		pattern, subtree = p, true
	}
	dirParts := strings.Split(dir, "/")
	patParts := strings.Split(pattern, "/")
	// Compare the common prefix component-wise.
	n := min(len(dirParts), len(patParts))
	for i := 0; i < n; i++ {
		if ok, err := path.Match(patParts[i], dirParts[i]); err != nil || !ok {
			return false
		}
	}
	// The pattern names something at or below dir, or dir lies inside a
	// subtree pattern.
	return len(patParts) >= len(dirParts) || subtree
}
