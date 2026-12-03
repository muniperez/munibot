package validate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const maxCheckOutput = 16 << 10

type CheckRun struct {
	Job     domain.Job
	Fence   domain.Fence
	Project domain.Project
}

type CheckRunner interface {
	RunChecks(context.Context, CheckRun) ([]ports.ExecResult, error)
}

// Checkout allocates a fresh checkout with no shared writable Git state.
// Implementations verify the exact SHA and lease and durably attribute the
// checkout and sandbox owner to the job before creating resources.
type Checkout interface {
	Open(context.Context, CheckRun) (tree ports.Worktree, cleanup func(context.Context) error, err error)
}

type CheckSandbox interface {
	CreateSandbox(context.Context, ports.SandboxSpec) (ports.Sandbox, error)
	Exec(context.Context, string, ports.ExecSpec) (ports.ExecResult, error)
	StopSandbox(context.Context, string, time.Duration) error
	RemoveSandbox(context.Context, string) error
}

// SandboxChecks runs trusted argv directly with no provider credentials,
// delivery credentials, or network access.
type SandboxChecks struct {
	Checkout Checkout
	Sandbox  CheckSandbox
	Image    string
	Limits   ports.SandboxLimits
}

func verifyCheckConfig(checks []domain.Check) error {
	seen := make(map[string]bool)
	for _, check := range checks {
		if check.ID == "" || seen[check.ID] || len(check.Argv) == 0 || check.Argv[0] == "" ||
			check.Timeout <= 0 || (check.Dir != "" && check.Dir != "." && !safePath(check.Dir)) {
			return precondition("invalid_check_config", "check requires a unique ID, argv, repository-relative directory and positive timeout")
		}
		for _, arg := range check.Argv {
			if strings.ContainsRune(arg, '\x00') {
				return precondition("invalid_check_config", "check argv cannot contain NUL")
			}
		}
		seen[check.ID] = true
	}
	return nil
}

func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

func (c SandboxChecks) RunChecks(ctx context.Context, run CheckRun) (results []ports.ExecResult, err error) {
	if err := verifyCheckConfig(run.Project.Checks); err != nil {
		return nil, err
	}
	if len(run.Project.Checks) == 0 {
		return nil, nil
	}
	if c.Checkout == nil || c.Sandbox == nil || c.Image == "" {
		return nil, precondition("checks_unconfigured", "configured checks require an isolated checkout and sandbox")
	}
	tree, release, err := c.Checkout.Open(ctx, run)
	if err != nil {
		return nil, fmt.Errorf("open check checkout: %w", err)
	}
	if release == nil {
		return nil, precondition("cleanup_unconfigured", "validation checkout cleanup is required")
	}
	safeToRelease := true
	defer func() {
		if safeToRelease {
			clean, cancel := cleanupContext(ctx)
			defer cancel()
			if e := release(clean); e != nil {
				err = errors.Join(err, fmt.Errorf("release check checkout: %w", e))
			}
		}
	}()
	if tree.HeadSHA != run.Job.HeadSHA || !filepath.IsAbs(tree.Path) ||
		tree.Owner.WorkspaceID != run.Job.WorkspaceID || tree.Owner.JobID != run.Job.ID || tree.Owner.RunID.IsZero() {
		return nil, precondition("checkout_mismatch", "check checkout has uncertain ownership or revision")
	}
	box, err := c.Sandbox.CreateSandbox(ctx, ports.SandboxSpec{
		Owner: tree.Owner, Image: c.Image, WorktreePath: tree.Path, Limits: c.Limits, Network: ports.NetworkNone,
	})
	if err != nil {
		// The sandbox may have been created despite a lost response. Recovery
		// uses its attributed owner to stop it before removing its checkout.
		safeToRelease = false
		return nil, fmt.Errorf("create check sandbox: %w", err)
	}
	if box.ID == "" || box.Owner != tree.Owner {
		safeToRelease = false
		return nil, precondition("sandbox_mismatch", "check sandbox has uncertain ownership")
	}
	defer func() {
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		if e := c.Sandbox.StopSandbox(clean, box.ID, 10*time.Second); e != nil {
			safeToRelease = false
			err = errors.Join(err, fmt.Errorf("confirm check sandbox stopped: %w", e))
		} else if e := c.Sandbox.RemoveSandbox(clean, box.ID); e != nil {
			safeToRelease = false
			err = errors.Join(err, fmt.Errorf("remove check sandbox: %w", e))
		}
	}()
	for _, check := range run.Project.Checks {
		result, err := c.Sandbox.Exec(ctx, box.ID, ports.ExecSpec{
			Argv: check.Argv, Dir: check.Dir, Timeout: check.Timeout, MaxOutputBytes: maxCheckOutput,
		})
		if err != nil {
			return results, fmt.Errorf("execute configured check: %w", err)
		}
		results = append(results, result)
	}
	return results, nil
}
