package validate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

func TestGitPreparesDivergentMergeWithoutMovingRefs(t *testing.T) {
	dir := t.TempDir()
	gitCmd := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, data string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600))
		gitCmd("add", "--", name)
		gitCmd("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture")
	}
	gitCmd("init", "--initial-branch=main")
	write("shared", "original\n")
	base := gitCmd("rev-parse", "HEAD")
	gitCmd("switch", "-c", "task")
	write("task file", "task\n")
	write("shared", "task\n")
	source := gitCmd("rev-parse", "HEAD")
	gitCmd("switch", "main")
	write("other", "other\n")
	old := gitCmd("rev-parse", "HEAD")
	gitCmd("clone", "--bare", ".", "mirror.git")
	g := GitCLI{MirrorPath: func(context.Context, domain.Repository) (string, error) {
		return filepath.Join(dir, "mirror.git"), nil
	}}
	ctx, r := t.Context(), domain.Repository{}
	history, err := g.LinearHistory(ctx, r, base, source)
	must(t, err)
	if len(history) != 2 || history[1] != source {
		t.Fatalf("unexpected task history: %v", history)
	}
	result, err := g.PrepareMerge(ctx, r, old, source, "example")
	must(t, err)
	changes, err := g.Changes(ctx, r, old, result)
	must(t, err)
	if diff, err := g.Diff(ctx, r, old, result); err != nil || !strings.Contains(diff, "+task") || len(changes) != 2 {
		t.Fatalf("wrong merge result: %v %v %q", changes, err, diff)
	}
	if actual := gitCmd("--git-dir=mirror.git", "rev-parse", "refs/heads/main"); actual != old {
		t.Fatalf("merge preparation moved ref: %s", actual)
	}
	if _, err := g.LinearHistory(ctx, r, old, result); domain.CodeOf(err) != "invalid_task_history" {
		t.Fatalf("task merge history was accepted: %v", err)
	}
	write("shared", "conflict\n")
	other := gitCmd("rev-parse", "HEAD")
	gitCmd("--git-dir=mirror.git", "fetch", ".", "main")
	if _, err := g.PrepareMerge(ctx, r, other, source, "example"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected a merge conflict, got %v", err)
	}
}

func TestReviewSelectsBeforeStartAndNeverFallsBackAfterError(t *testing.T) {
	f := newFixture(t, domain.PolicyNone)
	worker := func(provider workers.ProviderID) *fake.Worker {
		return fake.New(fake.Options{Provider: provider, Transport: workers.ACP, Script: []workers.Event{
			{Kind: workers.EventAssistantMessage, Text: `{"verdict":"pass","findings":[]}`},
		}})
	}
	reg, err := workers.NewRegistry(
		workers.Registration{Worker: worker(workers.ProviderCopilot), Transport: workers.ACP},
		workers.Registration{Worker: worker(workers.ProviderCodex), Transport: workers.ACP},
	)
	must(t, err)
	starts := []workers.ProviderID{}
	host := reviewHostFunc(func(ctx context.Context, run CheckRun, sel workers.Selection, req workers.StartRequest) (workers.Session, func(context.Context) error, error) {
		starts = append(starts, sel.Provider)
		if req.RepositoryRevision != run.Job.HeadSHA || !req.Policy.RequirePermissionMediation || req.Policy.Role != workers.RoleManager {
			t.Fatal("reviewer request is not restricted to the candidate")
		}
		if sel.Provider == workers.ProviderCodex {
			return nil, nil, errLost
		}
		req.WorkingDir, req.AttemptID = t.TempDir(), "fresh-review"
		session, err := sel.Worker.Start(ctx, req)
		return session, func(context.Context) error { return nil }, err
	})
	r := RouteReviewer{
		Registry: reg, Host: host, Primary: workers.SelectionRequest{
			Provider: workers.ProviderCopilot, Model: "test-model", Policy: workers.PolicyContext{RequirePermissionMediation: true},
		},
		Alternates: []workers.SelectionRequest{{Provider: workers.ProviderCodex, Model: "test-model"}},
	}
	in := ReviewInput{CheckRun: CheckRun{Job: f.job}, ImplementationProviders: []workers.ProviderID{workers.ProviderCopilot}}
	if _, err := r.Review(t.Context(), in); !errors.Is(err, errLost) || !slices.Equal(starts, []workers.ProviderID{workers.ProviderCodex}) {
		t.Fatalf("unexpected start/fallback: %v %v", starts, err)
	}
	r.Alternates = []workers.SelectionRequest{{Provider: workers.ProviderGemini, Model: "test-model"}}
	out, err := r.Review(t.Context(), in)
	must(t, err)
	if _, err := ParseVerdict(out.Answer); err != nil || out.Provider != workers.ProviderCopilot ||
		!strings.Contains(out.Reason, "no verified configured different-provider route") {
		t.Fatalf("primary route use was not explicit: %+v %v", out, err)
	}
}

func TestReviewRejectsAmbiguousOrUnboundedVerdicts(t *testing.T) {
	for _, raw := range []string{
		`{"verdict":"pass","verdict":"pass","findings":[]}`,
		`{"verdict":"pass","findings":[],"comment":"trailing"}`,
		`{"verdict":"pass","findings":null}`,
		`{"verdict":"pass","findings":[]} trailing`,
		`{"verdict":"changes_required","findings":["  "]}`,
		`{"verdict":"changes_required","findings":["` + strings.Repeat("x", 1001) + `"]}`,
	} {
		if _, err := ParseVerdict(raw); domain.CodeOf(err) != "invalid_review" {
			t.Errorf("accepted malformed verdict: %q, err=%v", raw, err)
		}
	}
}

type reviewHostFunc func(context.Context, CheckRun, workers.Selection, workers.StartRequest) (workers.Session, func(context.Context) error, error)

func (f reviewHostFunc) StartReview(ctx context.Context, run CheckRun, sel workers.Selection, req workers.StartRequest) (workers.Session, func(context.Context) error, error) {
	return f(ctx, run, sel, req)
}

func TestSandboxChecksUseNoCredentialsOrNetwork(t *testing.T) {
	f := newFixture(t, domain.PolicyNone)
	f.project.Checks = append(f.project.Checks, domain.Check{ID: "lint", Argv: []string{"go", "vet", "./..."}, Dir: "src", Timeout: time.Minute})
	box := &checkSandboxFake{}
	stage := SandboxChecks{Image: "test-image", Sandbox: box, Checkout: checkoutFunc(func(_ context.Context, run CheckRun) (ports.Worktree, func(context.Context) error, error) {
		owner := ports.ResourceOwner{JobID: run.Job.ID, WorkspaceID: run.Job.WorkspaceID, RunID: ports.NewID[domain.RunID](ports.RandomIDs{})}
		tree := ports.Worktree{Owner: owner, Path: t.TempDir(), HeadSHA: run.Job.HeadSHA}
		return tree, func(context.Context) error {
			if !box.stopped || !box.removed {
				t.Fatal("checkout was released before the sandbox stopped")
			}
			return nil
		}, nil
	})}
	results, err := stage.RunChecks(t.Context(), CheckRun{Job: f.job, Project: f.project})
	must(t, err)
	if len(results) != 2 || !slices.Equal(box.dirs, []string{".", "src"}) ||
		box.spec.Provider != "" || box.spec.CredentialRef != "" || box.spec.Network != ports.NetworkNone {
		t.Fatalf("checks were not ordered and isolated: %+v", box)
	}
}

type checkoutFunc func(context.Context, CheckRun) (ports.Worktree, func(context.Context) error, error)

func (f checkoutFunc) Open(ctx context.Context, run CheckRun) (ports.Worktree, func(context.Context) error, error) {
	return f(ctx, run)
}

type checkSandboxFake struct {
	spec             ports.SandboxSpec
	dirs             []string
	stopped, removed bool
}

func (f *checkSandboxFake) CreateSandbox(_ context.Context, spec ports.SandboxSpec) (ports.Sandbox, error) {
	f.spec = spec
	return ports.Sandbox{ID: "sandbox", Owner: spec.Owner}, nil
}
func (f *checkSandboxFake) Exec(_ context.Context, _ string, spec ports.ExecSpec) (ports.ExecResult, error) {
	f.dirs = append(f.dirs, spec.Dir)
	if len(spec.Env) != 0 || spec.MaxOutputBytes == 0 || spec.Timeout <= 0 {
		return ports.ExecResult{}, errors.New("unsafe check spec")
	}
	return ports.ExecResult{}, nil
}
func (f *checkSandboxFake) StopSandbox(context.Context, string, time.Duration) error {
	f.stopped = true
	return nil
}
func (f *checkSandboxFake) RemoveSandbox(context.Context, string) error {
	f.removed = true
	return nil
}
