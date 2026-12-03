package dispatch

import (
	"context"
	"strings"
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

// commitLeftovers is a safety net run after a successful implementer session
// and before the sandbox stops (which imports its branch commits): it commits
// any uncommitted worktree changes on the run branch. It runs Git inside the
// sandbox, so the untrusted repository config and hooks can do nothing the
// worker could not already do there. Failures are logged and leave the
// branch as the worker left it.
func (d *Dispatcher) commitLeftovers(ctx context.Context, s ports.Sandbox, dir, branch, title string) {
	if s.ID == "" || ctx.Err() != nil {
		return
	}
	log := d.Logger.With("sandbox", s.ID, "branch", branch)
	git := func(args ...string) (ports.ExecResult, bool) {
		argv := append([]string{"git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false"}, args...)
		res, err := d.Sandboxes.Exec(ctx, s.ID, ports.ExecSpec{
			Argv: argv, Dir: dir, Timeout: commitExecTimeout, MaxOutputBytes: 4096,
		})
		if err != nil || res.TimedOut {
			log.Warn("post-session commit check failed", "step", args[0], "error", err, "timed_out", res.TimedOut)
			return res, false
		}
		return res, true
	}
	res, ok := git("symbolic-ref", "-q", "HEAD")
	if !ok {
		return
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Output) != "refs/heads/"+branch {
		log.Warn("post-session commit skipped: run branch is not checked out")
		return
	}
	if res, ok = git("add", "-A"); !ok || res.ExitCode != 0 {
		log.Warn("post-session commit skipped: staging failed", "exit_code", res.ExitCode)
		return
	}
	if res, ok = git("diff", "--cached", "--quiet"); !ok || res.ExitCode != 1 {
		return // Exit 0: nothing left uncommitted.
	}
	if res, ok = git("commit", "--no-verify", "-q", "-m", leftoverMessage(title)); !ok || res.ExitCode != 0 {
		log.Warn("post-session commit failed", "exit_code", res.ExitCode)
		return
	}
	log.Info("committed changes the worker left uncommitted")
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
