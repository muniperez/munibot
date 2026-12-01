package recovery

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// HolderID returns the lease holder identity for a component of the daemon
// instance boot, e.g. "dispatch@<boot>". Launchers (dispatcher, chat) and
// recovery should use it so recovery can tell holders of a previous boot
// from live ones.
func HolderID(component, boot string) string { return component + "@" + boot }

// holderBoot returns the boot ID of a holder built with [HolderID], or "".
func holderBoot(holder string) string {
	if i := strings.LastIndex(holder, "@"); i >= 0 {
		return holder[i+1:]
	}
	return ""
}

// observation is the first time recovery found a run's leases free in this
// boot, with the attributed resources seen then.
type observation struct {
	at        time.Time
	resources []string
}

// quiescent reports whether the previous holders of run can no longer
// create a sandbox, checkout, or session for it, so its resources and slot
// may be reclaimed. Taking over the leases fences store writes but not a
// Docker create or `git worktree add` already in flight, so an empty scan
// alone proves nothing. A run is quiescent when either:
//
//   - boot: on the startup pass, every expired holder of the run's leases
//     belongs to a previous boot (see [HolderID]). With at most one daemon
//     per store, the previous boot's processes are gone; leases released
//     before startup were released by that boot too.
//   - grace: the run's leases have been free (and taken over each pass) for
//     at least Options.LaunchGrace, longer than any launch step, and a scan
//     after the grace shows no attributed resource that the first scan did
//     not. A new resource restarts the grace.
func (p *pass) quiescent(ctx context.Context, run domain.Run, keys []domain.LeaseKey) (bool, error) {
	if p.startup && p.r.opts.Boot != "" && p.previousBoot(keys) {
		return true, nil
	}
	now := p.r.Clock.Now()
	seen, err := p.attributed(ctx, run)
	if err != nil {
		return false, err
	}
	obs, ok := p.r.observed[run.ID]
	if !ok || slices.ContainsFunc(seen, func(r string) bool { return !slices.Contains(obs.resources, r) }) {
		p.r.observed[run.ID] = observation{at: now, resources: seen}
		return p.r.opts.LaunchGrace == 0, nil
	}
	return !now.Before(obs.at.Add(p.r.opts.LaunchGrace)), nil
}

func (p *pass) previousBoot(keys []domain.LeaseKey) bool {
	for _, k := range keys {
		l, ok := p.expired[k]
		if !ok {
			continue
		}
		if b := holderBoot(l.Holder); b == "" || b == p.r.opts.Boot {
			return false
		}
	}
	return true
}

// attributed lists the sandboxes and checkouts attributed to run.
func (p *pass) attributed(ctx context.Context, run domain.Run) ([]string, error) {
	var out []string
	boxes, err := p.r.Sandboxes.ListSandboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sandboxes: %w", err)
	}
	for _, b := range boxes {
		if b.Owner.RunID == run.ID || (run.SandboxID != "" && b.ID == run.SandboxID) {
			out = append(out, "sandbox:"+b.ID)
		}
	}
	if !run.JobID.IsZero() {
		trees, err := p.r.Worktrees.ListWorktrees(ctx)
		if err != nil {
			return nil, fmt.Errorf("list worktrees: %w", err)
		}
		for _, t := range trees {
			if t.Owner.RunID == run.ID || (run.WorktreePath != "" && t.Path == run.WorktreePath) {
				out = append(out, "worktree:"+t.Path)
			}
		}
	}
	return out, nil
}
