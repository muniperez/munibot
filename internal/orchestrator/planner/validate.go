package planner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/policy"
	"github.com/muniperez/munibot/internal/workers"
)

const maxIssues = 32

// Issue is one safe validation finding. Path is a JSON pointer into the plan
// using only schema keys, indexes and validated task IDs; Message never
// echoes untrusted values such as paths or free text.
type Issue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationError reports why a planner answer was rejected.
type ValidationError struct {
	Issues []Issue
}

func (e *ValidationError) Error() string {
	if len(e.Issues) == 0 {
		return "plan is invalid"
	}
	parts := make([]string, 0, len(e.Issues))
	for _, is := range e.Issues {
		parts = append(parts, fmt.Sprintf("%s: %s", is.Path, is.Message))
	}
	return "plan is invalid: " + strings.Join(parts, "; ")
}

// Constraints are the trusted, operator-controlled inputs that a plan must
// satisfy. A plan cannot widen them.
type Constraints struct {
	// Checkout is the absolute path of a checkout of the pinned base. It is
	// used to refuse symlinks, case aliases and type mismatches.
	Checkout string
	// EligibleProviders lists provider IDs the plan may suggest.
	EligibleProviders []string
	// AllowedPaths optionally restricts ownership to these roots, in the
	// owned_paths format. Empty allows the whole repository.
	AllowedPaths []string
	// ProtectedPaths adds project-designated protected paths to the built-in
	// CI set; ProtectedOptIns opts protected paths in. Both use the patterns
	// of policy.ProjectPolicy.
	ProtectedPaths  []string
	ProtectedOptIns []string
}

// Validate applies the semantic rules of the planner contract that JSON Schema
// cannot express. It assumes doc already passed Parse.
func Validate(doc domain.PlanDocument, c Constraints) error {
	v := validator{c: c, dirCache: map[string]map[string]bool{}}
	v.run(doc)
	if len(v.issues) > 0 {
		return &ValidationError{Issues: v.issues}
	}
	return nil
}

type validator struct {
	c        Constraints
	issues   []Issue
	dirCache map[string]map[string]bool
}

func (v *validator) add(p, code, msg string) {
	if len(v.issues) < maxIssues {
		v.issues = append(v.issues, Issue{Path: p, Code: code, Message: msg})
	}
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

func (v *validator) run(doc domain.PlanDocument) {
	if doc.SchemaVersion != domain.PlanSchemaVersion {
		v.add("/schema_version", "schema_version", "unsupported schema version")
	}
	if blank(doc.Summary) {
		v.add("/summary", "blank", "summary is blank")
	}
	v.criteria("/acceptance", doc.Acceptance)

	index := make(map[string]int, len(doc.Subtasks))
	for i, t := range doc.Subtasks {
		p := fmt.Sprintf("/subtasks/%d", i)
		if _, dup := index[t.ID]; dup {
			v.add(p+"/id", "duplicate_id", "duplicate task ID")
		} else {
			index[t.ID] = i
		}
		if blank(t.Title) {
			v.add(p+"/title", "blank", "title is blank")
		}
		if blank(t.Instructions) {
			v.add(p+"/instructions", "blank", "instructions are blank")
		}
		v.criteria(p+"/acceptance", t.Acceptance)
		if t.SuggestedProvider != "" && !slices.Contains(v.c.EligibleProviders, t.SuggestedProvider) {
			v.add(p+"/suggested_provider", "provider_not_eligible", "suggested provider is not an eligible provider")
		}
		for j, path := range t.OwnedPaths {
			v.ownedPath(fmt.Sprintf("%s/owned_paths/%d", p, j), path)
		}
	}
	graphOK := true
	for i, t := range doc.Subtasks {
		for j, dep := range t.DependsOn {
			p := fmt.Sprintf("/subtasks/%d/depends_on/%d", i, j)
			switch _, ok := index[dep]; {
			case dep == t.ID:
				v.add(p, "self_dependency", "task depends on itself")
				graphOK = false
			case !ok:
				v.add(p, "unknown_dependency", "dependency names an unknown task")
				graphOK = false
			}
		}
	}
	if !graphOK || len(index) != len(doc.Subtasks) {
		return
	}
	ancestors, ok := ancestorSets(doc.Subtasks, index)
	if !ok {
		v.add("/subtasks", "cycle", "task dependencies contain a cycle")
		return
	}
	v.overlaps(doc.Subtasks, ancestors)
}

func (v *validator) criteria(p string, items []string) {
	for i, s := range items {
		if blank(s) {
			v.add(fmt.Sprintf("%s/%d", p, i), "blank", "acceptance criterion is blank")
		}
	}
}

// ancestorSets returns, per task index, the set of tasks it transitively
// depends on, or false if the graph has a cycle.
func ancestorSets(tasks []domain.PlanTask, index map[string]int) ([]map[int]bool, bool) {
	const (
		unvisited = iota
		active
		done
	)
	state := make([]int, len(tasks))
	anc := make([]map[int]bool, len(tasks))
	var visit func(i int) bool
	visit = func(i int) bool {
		switch state[i] {
		case active:
			return false
		case done:
			return true
		}
		state[i] = active
		set := map[int]bool{}
		for _, dep := range tasks[i].DependsOn {
			d := index[dep]
			if !visit(d) {
				return false
			}
			set[d] = true
			for a := range anc[d] {
				set[a] = true
			}
		}
		anc[i], state[i] = set, done
		return true
	}
	for i := range tasks {
		if !visit(i) {
			return nil, false
		}
	}
	return anc, true
}

// overlaps requires a dependency path between any two tasks whose ownership
// overlaps. Comparison is case-insensitive so that tasks cannot collide on a
// case-insensitive filesystem.
func (v *validator) overlaps(tasks []domain.PlanTask, anc []map[int]bool) {
	for i := range tasks {
		for j := i + 1; j < len(tasks); j++ {
			if anc[i][j] || anc[j][i] {
				continue
			}
			if ownershipOverlaps(tasks[i].OwnedPaths, tasks[j].OwnedPaths) {
				v.add(fmt.Sprintf("/subtasks/%d/owned_paths", j), "unordered_overlap",
					fmt.Sprintf("ownership overlaps task %q without a dependency path ordering them", tasks[i].ID))
			}
		}
	}
}

func ownershipOverlaps(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if pathsOverlap(x, y) {
				return true
			}
		}
	}
	return false
}

// pathsOverlap treats equal entries and any component-prefix relation as
// overlap: a directory contains its subtree, and a file cannot coexist with
// a directory of the same name.
func pathsOverlap(a, b string) bool {
	a = strings.ToLower(strings.TrimSuffix(a, "/"))
	b = strings.ToLower(strings.TrimSuffix(b, "/"))
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// ownedPath checks the literal syntax, project policy and pinned checkout for
// one owned_paths entry.
func (v *validator) ownedPath(p, entry string) {
	rel, isDir, reason := checkSyntax(entry)
	if reason != "" {
		v.add(p, "invalid_path", reason)
		return
	}
	if len(v.c.AllowedPaths) > 0 && !slices.ContainsFunc(v.c.AllowedPaths, func(root string) bool { return covers(root, entry) }) {
		v.add(p, "path_not_allowed", "path is outside the project's allowed paths")
		return
	}
	if !filepath.IsAbs(v.c.Checkout) {
		v.add(p, "checkout_unavailable", "pinned checkout is unavailable for path checks")
		return
	}
	if reason := v.checkCheckout(rel, isDir); reason != "" {
		v.add(p, "path_alias", reason)
		return
	}
	if reason := v.checkPolicy(rel, entry, isDir); reason != "" {
		v.add(p, "path_denied", reason)
	}
}

// checkSyntax validates a literal repo-relative POSIX path and returns it
// without a trailing "/".
func checkSyntax(entry string) (rel string, isDir bool, reason string) {
	if strings.ContainsFunc(entry, unicode.IsControl) {
		return "", false, "path contains control characters"
	}
	if strings.Contains(entry, `\`) {
		return "", false, "path contains a backslash"
	}
	if strings.ContainsAny(entry, "*?[]{}") {
		return "", false, "path contains glob characters"
	}
	if strings.HasPrefix(entry, "/") {
		return "", false, "path is absolute"
	}
	rel, isDir = strings.CutSuffix(entry, "/")
	for _, part := range strings.Split(rel, "/") {
		switch {
		case part == "" || part == "." || part == "..":
			return "", false, "path has an empty, '.' or '..' component"
		case strings.EqualFold(part, ".git"):
			return "", false, "path names Git internals"
		}
	}
	return rel, isDir, ""
}

// covers reports whether root (owned_paths format) contains entry.
func covers(root, entry string) bool {
	if dir, ok := strings.CutSuffix(root, "/"); ok {
		e := strings.TrimSuffix(entry, "/")
		return e == dir || strings.HasPrefix(e, dir+"/")
	}
	return !strings.HasSuffix(entry, "/") && entry == root
}

// builtinProtectedDirs mirrors the CI directories that policy protects, so a
// plan cannot own a parent directory covering them. Protected file names
// anywhere in a covered subtree are found by scanning the checkout.
var builtinProtectedDirs = []string{".github/workflows", ".circleci", ".buildkite"}

var protectedNames = map[string]bool{
	".gitlab-ci.yml": true, ".travis.yml": true, "azure-pipelines.yml": true, "jenkinsfile": true,
}

const maxScanEntries = 50000

var discardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// writeAllowed asks the permission policy whether a delegated task owning
// entry could write resource. This reuses its .git, protected-path, opt-in,
// secret and symlink-escape rules.
func (v *validator) writeAllowed(resource, entry string) (bool, string) {
	d := policy.Evaluator{Logger: discardLogger}.Evaluate(policy.Request{
		Permission: workers.PermissionRequest{ID: "plan-validation", Operation: string(policy.OpFileWrite), Resource: resource, Required: true},
		Policy:     workers.PolicyContext{Role: workers.RoleDelegated},
		Task:       policy.TaskScope{AttemptID: "plan-validation", WorktreeRoot: v.c.Checkout, OwnedPaths: []string{entry}},
		Project:    policy.ProjectPolicy{ProtectedPaths: v.c.ProtectedPaths, AllowedProtectedPaths: v.c.ProtectedOptIns},
		Now:        time.Now(),
	})
	return d.Verdict == policy.VerdictAllow, d.Reason
}

func (v *validator) checkPolicy(rel, entry string, isDir bool) string {
	if ok, reason := v.writeAllowed(rel, entry); !ok {
		return "path is outside project policy: " + reason
	}
	if !isDir {
		return ""
	}
	lower := strings.ToLower(rel) + "/"
	for _, p := range append(slices.Clone(builtinProtectedDirs), literalProtected(v.c.ProtectedPaths)...) {
		if strings.HasPrefix(strings.ToLower(p)+"/", lower) {
			if ok, _ := v.writeAllowed(p, entry); !ok {
				return "directory covers a protected path that is not opted in"
			}
		}
	}
	for _, pattern := range v.c.ProtectedPaths {
		prefix, isGlob := globPrefix(pattern)
		if !isGlob || prefix == "." {
			continue
		}
		// Refuse if the glob's region lies under the directory, or the
		// directory lies inside the glob's region.
		lp := strings.ToLower(prefix) + "/"
		if !strings.HasPrefix(lp, lower) && !strings.HasPrefix(lower, lp) {
			continue
		}
		if !slices.ContainsFunc(v.c.ProtectedOptIns, func(o string) bool { return strings.EqualFold(strings.TrimSpace(o), strings.TrimSpace(pattern)) }) {
			return "directory covers a protected path that is not opted in"
		}
	}
	return v.scanProtectedNames(rel, entry)
}

// literalProtected returns project protected patterns without glob
// characters, normalized to paths without a trailing "/" or "/**".
func literalProtected(patterns []string) []string {
	var out []string
	for _, p := range patterns {
		p = strings.TrimPrefix(strings.TrimSpace(p), "./")
		if strings.ContainsAny(p, "*?[") && !strings.HasSuffix(p, "/**") {
			continue
		}
		p = strings.TrimSuffix(strings.TrimSuffix(p, "/**"), "/")
		if p != "" && !strings.ContainsAny(p, "*?[") {
			out = append(out, p)
		}
	}
	return out
}

// globPrefix returns the literal directory prefix of a glob pattern.
func globPrefix(pattern string) (string, bool) {
	pattern = strings.TrimPrefix(strings.TrimSpace(pattern), "./")
	if strings.HasSuffix(pattern, "/**") && !strings.ContainsAny(strings.TrimSuffix(pattern, "/**"), "*?[") {
		return "", false
	}
	i := strings.IndexAny(pattern, "*?[")
	if i < 0 {
		return "", false
	}
	return path.Dir(pattern[:i] + "x"), true
}

// scanProtectedNames walks the owned directory in the pinned checkout for
// protected CI file names. The walk is bounded; write-time policy still
// protects anything beyond the bound.
func (v *validator) scanProtectedNames(rel, entry string) string {
	root := filepath.Join(v.c.Checkout, filepath.FromSlash(rel))
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() {
		return ""
	}
	var denied string
	seen := 0
	errStop := errors.New("stop")
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if seen++; seen > maxScanEntries {
			return errStop
		}
		if d.IsDir() && strings.EqualFold(d.Name(), ".git") {
			return filepath.SkipDir
		}
		if d.IsDir() || !protectedNames[strings.ToLower(d.Name())] {
			return nil
		}
		r, err := filepath.Rel(v.c.Checkout, p)
		if err != nil {
			return nil
		}
		if ok, _ := v.writeAllowed(filepath.ToSlash(r), entry); !ok {
			denied = "directory covers a protected path that is not opted in"
			return errStop
		}
		return nil
	})
	return denied
}

// checkCheckout refuses entries whose existing components are symlinks,
// differ in case from the on-disk name, or whose type contradicts the entry.
func (v *validator) checkCheckout(rel string, isDir bool) string {
	parts := strings.Split(rel, "/")
	cur := v.c.Checkout
	for i, part := range parts {
		names, ok := v.listDir(cur)
		if !ok {
			return ""
		}
		next := filepath.Join(cur, part)
		fi, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil {
			return "path cannot be inspected in the pinned checkout"
		}
		if !names[part] {
			return "path aliases an existing entry with different case"
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "path goes through a symlink"
		}
		last := i == len(parts)-1
		switch {
		case !last && !fi.IsDir():
			return "path goes through a non-directory"
		case last && isDir && !fi.IsDir():
			return "directory entry names an existing file"
		case last && !isDir && !fi.Mode().IsRegular():
			return "file entry names an existing directory or special file"
		}
		cur = next
	}
	return ""
}

func (v *validator) listDir(dir string) (map[string]bool, bool) {
	if names, ok := v.dirCache[dir]; ok {
		return names, true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name()] = true
	}
	v.dirCache[dir] = names
	return names, true
}
