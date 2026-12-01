package validate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/muniperez/munibot/internal/domain"
)

// Change describes one Git path before and after a tree change. Renames must
// be reported as two endpoints; an absent mode is "000000".
type Change struct{ Path, OldMode, NewMode string }

type Git interface {
	// LinearHistory returns all commits in (parent, source] in ancestry order,
	// rejecting merges, grafts and histories not rooted at parent.
	LinearHistory(context.Context, domain.Repository, string, string) ([]string, error)
	IsAncestor(context.Context, domain.Repository, string, string) (bool, error)
	Changes(context.Context, domain.Repository, string, string) ([]Change, error)
	// PrepareMerge returns a commit without changing any ref. A merge
	// conflict must return domain.ErrConflict.
	PrepareMerge(context.Context, domain.Repository, string, string, string) (string, error)
	// Diff returns the complete diff, or an error if it cannot be supplied.
	Diff(context.Context, domain.Repository, string, string) (string, error)
}

// GitCLI performs object-only operations on a trusted local bare mirror. It
// never resolves request-supplied paths and never contacts a remote.
type GitCLI struct {
	MirrorPath func(context.Context, domain.Repository) (string, error)
	// Binary may name an absolute, trusted Git executable.
	Binary string
}

const (
	maxHistory   = 1024
	maxGitOutput = 8 << 20
)

type boundedGitOutput struct {
	strings.Builder
	overflow bool
}

func (w *boundedGitOutput) Write(p []byte) (int, error) {
	left := maxGitOutput - w.Len()
	if len(p) > left {
		w.overflow = true
		p = p[:left]
		n, _ := w.Builder.Write(p)
		return n, errors.New("Git output exceeds limit")
	}
	return w.Builder.Write(p)
}

func (g GitCLI) run(ctx context.Context, repo domain.Repository, args ...string) (string, error) {
	if g.MirrorPath == nil {
		return "", precondition("mirror_unconfigured", "trusted mirror lookup is required")
	}
	mirror, err := g.MirrorPath(ctx, repo)
	if err != nil {
		return "", fmt.Errorf("locate trusted Git mirror: %w", err)
	}
	if !filepath.IsAbs(mirror) {
		return "", precondition("mirror_path_invalid", "trusted Git mirror must have an absolute path")
	}
	bin := g.Binary
	if bin == "" {
		bin = "git"
	} else if !filepath.IsAbs(bin) {
		return "", precondition("git_binary_invalid", "configured Git executable must have an absolute path")
	}
	cmd := exec.CommandContext(ctx, bin, append([]string{"--no-replace-objects", "--no-lazy-fetch", "--git-dir=" + mirror,
		"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_GRAFT_FILE=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=MuniBot", "GIT_AUTHOR_EMAIL=munibot@users.noreply.github.com",
		"GIT_COMMITTER_NAME=MuniBot", "GIT_COMMITTER_EMAIL=munibot@users.noreply.github.com"}
	out := new(boundedGitOutput)
	cmd.Stdout = out
	err = cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if out.overflow {
		return "", precondition("git_output_limit", "Git output exceeds validation limits")
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return out.String(), nil
}

func gitSHAs(shas ...string) error {
	for _, sha := range shas {
		if !validSHA(sha) {
			return precondition("invalid_commit", "Git operation requires complete object IDs")
		}
	}
	return nil
}

func (g GitCLI) LinearHistory(ctx context.Context, r domain.Repository, parent, source string) ([]string, error) {
	if err := gitSHAs(parent, source); err != nil {
		return nil, err
	}
	text, err := g.run(ctx, r, "rev-list", "--reverse", "--parents", "--max-count=1025", parent+".."+source, "--")
	if err != nil {
		return nil, err
	}
	var result []string
	last := parent
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) != 2 || !validSHA(fields[0]) || fields[1] != last || len(result) == maxHistory {
			return nil, precondition("invalid_task_history", "task history must be bounded and linear from the recorded parent")
		}
		last = fields[0]
		result = append(result, last)
	}
	if last != source {
		return nil, precondition("invalid_task_history", "task history does not end at the recorded result")
	}
	return result, nil
}

func (g GitCLI) IsAncestor(ctx context.Context, r domain.Repository, base, head string) (bool, error) {
	if err := gitSHAs(base, head); err != nil {
		return false, err
	}
	_, err := g.run(ctx, r, "merge-base", "--is-ancestor", base, head)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

func (g GitCLI) Changes(ctx context.Context, r domain.Repository, base, head string) ([]Change, error) {
	if err := gitSHAs(base, head); err != nil {
		return nil, err
	}
	text, err := g.run(ctx, r, "diff-tree", "-r", "--raw", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-commit-id", "-z", base, head, "--")
	if err != nil || text == "" {
		return nil, err
	}
	parts := strings.Split(strings.TrimSuffix(text, "\x00"), "\x00")
	if len(parts)%2 != 0 || !strings.HasSuffix(text, "\x00") {
		return nil, precondition("invalid_git_diff", "Git did not return valid raw path changes")
	}
	out := make([]Change, 0, len(parts)/2)
	for i := 0; i < len(parts); i += 2 {
		meta := strings.Fields(parts[i])
		if len(meta) != 5 || !strings.HasPrefix(meta[0], ":") || len(meta[4]) != 1 || !strings.Contains("ADMT", meta[4]) {
			return nil, precondition("invalid_git_diff", "Git returned an unsupported path change")
		}
		out = append(out, Change{Path: parts[i+1], OldMode: meta[0][1:], NewMode: meta[1]})
	}
	return out, nil
}

func (g GitCLI) PrepareMerge(ctx context.Context, r domain.Repository, old, source, key string) (string, error) {
	if !taskKey.MatchString(key) {
		return "", precondition("invalid_task_key", "merge requires a valid task key")
	}
	if ok, err := g.IsAncestor(ctx, r, source, old); ok || err != nil {
		return old, err
	}
	if ok, err := g.IsAncestor(ctx, r, old, source); ok || err != nil {
		return source, err
	}
	tree, err := g.run(ctx, r, "merge-tree", "--write-tree", "--no-messages", old, source)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", domain.Permanent(domain.KindConflict, "integration_conflict", "task merge conflicts with the job branch", nil)
	}
	if err != nil {
		return "", err
	}
	tree = strings.TrimSpace(tree)
	if err := gitSHAs(tree); err != nil {
		return "", err
	}
	commit, err := g.run(ctx, r, "-c", "commit.gpgSign=false", "commit-tree", tree, "-p", old, "-p", source, "-m", "Integrate task "+key)
	if err != nil {
		return "", err
	}
	commit = strings.TrimSpace(commit)
	return commit, gitSHAs(commit)
}

func (g GitCLI) Diff(ctx context.Context, r domain.Repository, base, head string) (string, error) {
	if err := gitSHAs(base, head); err != nil {
		return "", err
	}
	return g.run(ctx, r, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--binary", base, head, "--")
}

func safePath(p string) bool {
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") ||
		path.IsAbs(p) || p != path.Clean(p) || strings.Contains(p, `\`) || !utf8.ValidString(p) ||
		strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for c := range strings.SplitSeq(p, "/") {
		if strings.EqualFold(c, ".git") {
			return false
		}
	}
	return true
}

func owns(scope, file string) bool {
	return scope == file || (strings.HasSuffix(scope, "/") && strings.HasPrefix(file, scope))
}

func matchesProtected(p string, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(pattern), "./"))
		if prefix, ok := strings.CutSuffix(pattern, "/**"); ok {
			pattern = prefix + "/"
		}
		if strings.HasSuffix(pattern, "/") {
			if p == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(p, pattern) {
				return true
			}
		} else if p == pattern {
			return true
		} else if ok, _ := path.Match(pattern, p); ok {
			return true
		}
	}
	return false
}

func allowedPath(p string, project domain.Project, paths []string) bool {
	if !safePath(p) {
		return false
	}
	lower := strings.ToLower(p)
	protected := matchesProtected(lower, []string{".github/workflows/", ".circleci/", ".buildkite/"}) ||
		matchesProtected(path.Base(lower), []string{".gitlab-ci.yml", ".travis.yml", "azure-pipelines.yml", "jenkinsfile"}) ||
		matchesProtected(lower, project.ExtraProtectedPaths)
	if protected && !matchesProtected(lower, project.ProtectedPathOptIns) {
		return false
	}
	for _, scope := range paths {
		if safePath(strings.TrimSuffix(scope, "/")) && owns(scope, p) {
			return true
		}
	}
	return false
}

func checkChanges(project domain.Project, paths []string, changes []Change) error {
	validMode := func(m string) bool { return m == "000000" || m == "100644" || m == "100755" }
	for _, c := range changes {
		if !allowedPath(c.Path, project, paths) || !validMode(c.OldMode) || !validMode(c.NewMode) ||
			(c.OldMode == "000000" && c.NewMode == "000000") {
			return domain.Permanent(domain.KindPermissionDenied, "disallowed_task_change", "task changed a path or file type outside its effective policy", nil)
		}
	}
	return nil
}
