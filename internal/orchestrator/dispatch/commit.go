package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/muniperez/munibot/internal/ports"
)

// commitInstruction is appended to every implementer prompt: dispatch takes
// the run branch's committed head as the task result, so uncommitted edits
// are not part of it.
const commitInstruction = "When you finish, commit all of your changes to the current Git branch " +
	"(for example `git add -A && git commit -m \"<summary>\"`). Do not create or switch branches, " +
	"rewrite existing history, or push. Only committed work on this branch counts as your result."

func implementerPrompt(instructions string) string {
	return strings.TrimRight(instructions, "\n") + "\n\n" + commitInstruction
}

const commitExecTimeout = time.Minute

// errFinalize marks a worktree that could not be finalized: the attempt
// fails instead of recording a head that may be missing the worker's edits.
var errFinalize = errors.New("finalize task worktree")

// finalizer commits a successful session's leftover changes exactly once,
// either through the adapter's StartRequest.Finalize hook (before teardown
// may stop the sandbox) or by dispatch after the session.
type finalizer struct {
	d                  *Dispatcher
	sandbox            ports.Sandbox
	dir, branch, title string
	once               sync.Once
	started            atomic.Bool
	done               chan struct{}
	err                error
}

func newFinalizer(d *Dispatcher, s ports.Sandbox, dir, branch, title string) *finalizer {
	return &finalizer{d: d, sandbox: s, dir: dir, branch: branch, title: title, done: make(chan struct{})}
}

// run starts finalization under ctx, once, and waits for it until ctx ends.
func (f *finalizer) run(ctx context.Context) error {
	f.once.Do(func() {
		f.started.Store(true)
		go func() {
			defer close(f.done)
			f.err = f.d.commitLeftovers(ctx, f.sandbox, f.dir, f.branch, f.title)
		}()
	})
	return f.wait(ctx)
}

// wait waits for a started finalization until it completes or ctx ends, so
// a hung Exec cannot hold up cleanup.
func (f *finalizer) wait(ctx context.Context) error {
	select {
	case <-f.done:
		return f.err
	default:
	}
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errFinalize, context.Cause(ctx))
	}
}

// inProgress reports an unfinished merge, rebase, cherry-pick, revert or am,
// whose state must not be committed as the task result.
const inProgress = `for p in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD REBASE_HEAD rebase-merge rebase-apply sequencer; do
	f=$(git rev-parse --git-path "$p") || exit 2
	if [ -e "$f" ]; then echo "$p"; exit 3; fi
done`

// filtered prints the filter attribute of every staged change, given the
// isolated Git options as arguments. Paths go through a file in the Git
// directory because they may contain any byte but NUL.
const filtered = `set -e
f=$(git "$@" rev-parse --git-path munibot-finalize-paths)
git "$@" diff --cached --name-only -z --no-renames >"$f"
git "$@" check-attr -z --stdin filter <"$f" 2>/dev/null
rm -f "$f"`

// filteredPaths parses "path NUL filter NUL value NUL" records and returns
// the paths whose filter attribute is set.
func filteredPaths(out string) ([]string, error) {
	fields := strings.Split(out, "\x00")
	if fields[len(fields)-1] != "" || len(fields)%3 != 1 {
		return nil, errors.New("malformed check-attr output")
	}
	var paths []string
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+1] != "filter" {
			return nil, errors.New("malformed check-attr output")
		}
		if v := fields[i+2]; v != "unspecified" && v != "unset" {
			paths = append(paths, fields[i])
		}
	}
	return paths, nil
}

// commitLeftovers is the safety net for a successful implementer session:
// it commits any uncommitted worktree changes on the run branch before the
// sandbox stops and its commits are imported. Git runs inside the sandbox
// with daemon-controlled config: hooks, fsmonitor, signing, system and
// global config, and the repository's clean/smudge filters are disabled, so
// planted repository config cannot run commands. Any error means the
// branch may not hold the worker's edits.
func (d *Dispatcher) commitLeftovers(ctx context.Context, s ports.Sandbox, dir, branch, title string) error {
	fail := func(format string, args ...any) error {
		err := fmt.Errorf("%w: "+format, append([]any{errFinalize}, args...)...)
		d.Logger.Warn("post-session commit failed", "sandbox", s.ID, "branch", branch, "error", err)
		return err
	}
	if s.ID == "" {
		return fail("no sandbox")
	}
	env := map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_TERMINAL_PROMPT": "0"}
	safe := []string{"git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false", "-c", "commit.gpgSign=false"}
	execMax := func(limit int, argv ...string) (ports.ExecResult, error) {
		if err := ctx.Err(); err != nil {
			return ports.ExecResult{}, err
		}
		res, err := d.Sandboxes.Exec(ctx, s.ID, ports.ExecSpec{
			Argv: argv, Dir: dir, Env: env, Timeout: commitExecTimeout, MaxOutputBytes: limit,
		})
		if err == nil && (res.TimedOut || res.Truncated) {
			err = errors.New("git timed out or output was truncated")
		}
		return res, err
	}
	exec := func(argv ...string) (ports.ExecResult, error) { return execMax(64<<10, argv...) }

	// Filter names are read once. An agent that is still running (ACP
	// finalizes before teardown) could add a driver afterwards; that only
	// affects content integrity, which review covers, because this Git runs
	// in the same sandbox where the agent already executes code.
	res, err := exec(append(safe, "config", "--name-only", "--get-regexp", `^filter\.`)...)
	if err != nil || (res.ExitCode != 0 && res.ExitCode != 1) {
		return fail("list filters: exit %d: %v", res.ExitCode, err)
	}
	for _, name := range filterNames(res.Output) {
		if strings.ContainsRune(name, '=') {
			return fail("filter driver %q cannot be overridden", name)
		}
		safe = append(safe, "-c", "filter."+name+".clean=", "-c", "filter."+name+".smudge=",
			"-c", "filter."+name+".process=", "-c", "filter."+name+".required=false")
	}
	git := func(args ...string) (ports.ExecResult, error) { return exec(append(safe, args...)...) }

	switch res, err = git("symbolic-ref", "-q", "HEAD"); {
	case err != nil:
		return fail("resolve HEAD: %v", err)
	case res.ExitCode == 1:
		return fail("HEAD is detached; an operation may be in progress")
	case res.ExitCode != 0:
		return fail("resolve HEAD: exit %d", res.ExitCode)
	case strings.TrimSpace(res.Output) != "refs/heads/"+branch:
		return fail("worktree is not on the run branch")
	}
	switch res, err = exec("sh", "-c", inProgress); {
	case err != nil:
		return fail("check for unfinished operations: %v", err)
	case res.ExitCode == 3:
		return fail("unfinished %s in the worktree", strings.TrimSpace(res.Output))
	case res.ExitCode != 0:
		return fail("check for unfinished operations: exit %d", res.ExitCode)
	}
	if res, err = git("add", "-A"); err != nil || res.ExitCode != 0 {
		return fail("stage changes: exit %d: %v", res.ExitCode, err)
	}
	switch res, err = git("diff", "--cached", "--quiet", "--no-ext-diff", "--no-textconv"); {
	case err != nil:
		return fail("check staged changes: %v", err)
	case res.ExitCode == 0:
		return nil
	case res.ExitCode != 1:
		return fail("check staged changes: exit %d", res.ExitCode)
	}
	// Disabled filters would commit raw content (for example an LFS object
	// instead of its pointer), so filtered paths are left to the worker.
	res, err = execMax(16<<20, append([]string{"sh", "-c", filtered, "sh"}, safe[1:]...)...)
	if err != nil || res.ExitCode != 0 {
		return fail("check filter attributes: exit %d: %v", res.ExitCode, err)
	}
	if paths, err := filteredPaths(res.Output); err != nil {
		return fail("check filter attributes: %v", err)
	} else if len(paths) > 0 {
		return fail("uncommitted paths need a filter driver: %s", strings.Join(paths, ", "))
	}
	if res, err = git("commit", "--no-verify", "-q", "-m", leftoverMessage(title)); err != nil || res.ExitCode != 0 {
		return fail("commit: exit %d: %v", res.ExitCode, err)
	}
	d.Logger.Info("committed changes the worker left uncommitted", "sandbox", s.ID, "branch", branch)
	return nil
}

// filterNames extracts driver names from "filter.<name>.<key>" config keys.
func filterNames(out string) []string {
	var names []string
	seen := map[string]bool{}
	for line := range strings.Lines(out) {
		key, ok := strings.CutPrefix(strings.TrimSpace(line), "filter.")
		i := strings.LastIndexByte(key, '.')
		if !ok || i <= 0 || seen[key[:i]] {
			continue
		}
		seen[key[:i]] = true
		names = append(names, key[:i])
	}
	return names
}

func leftoverMessage(title string) string {
	title, _, _ = strings.Cut(strings.TrimSpace(title), "\n")
	if title = strings.TrimSpace(title); title == "" {
		return "Commit uncommitted task changes"
	}
	if r := []rune(title); len(r) > 60 {
		title = string(r[:60])
	}
	return "Commit uncommitted changes: " + title
}
