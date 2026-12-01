package app

import (
	"context"
	"errors"
	"testing"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/routing"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

const (
	fakeAccount = "claude-main"
	fakeVersion = "fake-v1"
	fakeModel   = "test-model"
)

// routedConfig configures one attested claude account on every role. Its
// adapter is a scripted fake (see fakeRegistration).
func routedConfig(t *testing.T) *config.Config {
	cfg := baseConfig(t)
	c := config.Candidate{Provider: "claude", Transport: string(fake.Headless), Model: fakeModel, Account: fakeAccount}
	all := []config.Candidate{c}
	cfg.Workers.Enabled = []string{"claude"}
	cfg.Workers.Accounts = []config.Account{{ID: fakeAccount, Provider: "claude", Executable: "/nonexistent/claude", Version: fakeVersion, HomeDir: t.TempDir(), Concurrency: 2}}
	cfg.Workers.Attestations = []config.Attestation{{Provider: "claude", Version: fakeVersion, Account: fakeAccount, Transport: string(fake.Headless), VerifiedAt: "2026-01-01", Claims: []string{"auth"}}}
	cfg.Workers.Routes = config.Routes{Default: config.RoleRoutes{Planner: all, Implementer: all, Reviewer: all, Chat: all}}
	cfg.Sandbox.Image = "example.invalid/worker@sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"
	return cfg
}

// fakeRegistration registers a scripted fake as the claude account. script
// builds the worker bound to a sandbox launcher.
func fakeRegistration(script func(workers.Launcher) workers.Worker) routing.Registration {
	caps := fake.DefaultCapabilities(fake.Headless)
	caps.CredentialRef = fakeAccount
	probe := fake.New(fake.Options{Provider: workers.ProviderClaudeCode, Transport: fake.Headless, Capabilities: &caps})
	if script == nil {
		script = func(workers.Launcher) workers.Worker { return probe }
	}
	return routing.Registration{
		Account: fakeAccount, Transport: fake.Headless, Probe: probe,
		Build: func(l workers.Launcher) (workers.Worker, error) { return script(l), nil },
	}
}

func TestBuildWiresConfiguredRoutes(t *testing.T) {
	g, _ := build(t, routedConfig(t), func(d *Deps) {
		d.Registrations = []routing.Registration{fakeRegistration(nil)}
	})
	ctx := context.Background()
	ws := domain.WorkspaceID{}
	job := domain.Job{Ownership: domain.Ownership{WorkspaceID: ws}}
	project := domain.Project{Name: "p"}
	notConfigured := func(err error) bool {
		var e *domain.Error
		return errors.As(err, &e) && e.Code == "route_not_configured"
	}
	if _, err := g.routing.ChatTarget(ctx, ws); err != nil {
		t.Errorf("chat target: %v", err)
	}
	if r, err := g.routing.Route(ctx, job, project); err != nil || r.Provider != workers.ProviderClaudeCode {
		t.Errorf("planner route = %+v, %v", r, err)
	}
	r, err := g.routing.Resolve(ctx, job, project, domain.Subtask{}, domain.WorkerRoute{})
	if err != nil || r.Sandbox.CredentialRef != fakeAccount || r.Sandbox.Image == unconfiguredImage {
		t.Errorf("work route = %+v, %v", r, err)
	}

	// The same graph without routes fails closed.
	cfg := routedConfig(t)
	cfg.Workers.Routes = config.Routes{}
	g, _ = build(t, cfg, func(d *Deps) { d.Registrations = []routing.Registration{fakeRegistration(nil)} })
	if _, err := g.routing.ChatTarget(ctx, ws); !notConfigured(err) {
		t.Errorf("unrouted chat = %v, want route_not_configured", err)
	}
	if _, err := g.routing.Resolve(ctx, job, project, domain.Subtask{}, domain.WorkerRoute{}); !notConfigured(err) {
		t.Errorf("unrouted work = %v, want route_not_configured", err)
	}
}
