package routing

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

type probe struct {
	workers.Worker
	id     workers.ProviderID
	caps   workers.Capabilities
	calls  int
	launch workers.Launcher
}

func (p *probe) ID() workers.ProviderID { return p.id }
func (p *probe) Capabilities(context.Context) (workers.Capabilities, error) {
	p.calls++
	return p.caps, nil
}

type quotaFake struct {
	decisions map[string]quota.Decision
	calls     []quota.Request
}

func (q *quotaFake) Decide(_ context.Context, req quota.Request) (quota.Decision, error) {
	q.calls = append(q.calls, req)
	if d, ok := q.decisions[req.AccountRef]; ok {
		return d, nil
	}
	return quota.Decision{Action: quota.ActionProceed}, nil
}

const headless workers.Transport = "headless-fixture"

var (
	primary = config.Candidate{Provider: "claude", Transport: string(headless), Model: "primary-model", Account: "primary"}
	other   = config.Candidate{Provider: "codex", Transport: "acp", Model: "other-model", Account: "other"}
)

type fixture struct {
	cfg    config.Workers
	deps   Dependencies
	opts   Options
	quota  *quotaFake
	probes map[key]*probe
}

func setup() *fixture {
	q := &quotaFake{decisions: make(map[string]quota.Decision)}
	f := &fixture{
		cfg: config.Workers{
			Capacity: config.Capacity{
				Work: config.Pool{Global: 4, Workspace: 2, Provider: 4, Account: 2},
				Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1},
			},
			Routes: config.Routes{
				Default: config.RoleRoutes{
					Planner: []config.Candidate{primary}, Reviewer: []config.Candidate{primary, other},
					Implementer: []config.Candidate{primary, other},
				},
				ReviewerDistinctProvider: true,
				Projects: map[string]config.RoleRoutes{
					"override": {Planner: []config.Candidate{other}, Implementer: []config.Candidate{other}},
				},
			},
		},
		deps:   Dependencies{Quota: q, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		opts:   Options{ChatWorkingDir: "/chat-scratch", WorkSandbox: ports.SandboxSpec{Image: "fixture", Network: ports.NetworkNone}},
		quota:  q,
		probes: make(map[key]*probe),
	}
	f.add(primary, workers.ACP)
	f.add(primary, headless)
	f.add(other, workers.ACP)
	return f
}

func (f *fixture) add(c config.Candidate, t workers.Transport) {
	if _, ok := f.cfg.Account(c.Account); !ok {
		f.cfg.Accounts = append(f.cfg.Accounts, config.Account{ID: c.Account, Provider: c.Provider, Version: "1.2.3", Concurrency: 3})
	}
	f.cfg.Attestations = append(f.cfg.Attestations, config.Attestation{
		Provider: c.Provider, Version: "1.2.3", Account: c.Account, Transport: string(t),
		VerifiedAt: "2026-01-01", Claims: []string{"auth"},
	})
	p := &probe{
		id: providerID(c.Provider),
		caps: workers.Capabilities{
			Runtime:       workers.Runtime{CLIVersion: "1.2.3", AdapterVersion: "fixture", SDKVersion: "fixture"},
			CredentialRef: workers.CredentialRef(c.Account), Authentication: workers.Supported,
			Transports: map[workers.Transport]workers.Support{t: workers.Supported},
			Models:     []workers.ModelCapability{{ID: c.Model}},
			Features: map[workers.Feature]workers.Support{
				workers.FeaturePermissionRequests: workers.Supported, workers.FeaturePermissionPause: workers.Supported,
			},
		},
	}
	p.caps.Verification = workers.Verification{At: time.Unix(1, 0), Runtime: p.caps.Runtime, TestedRange: p.caps.Runtime.CLIVersion}
	if t != workers.ACP {
		p.caps.Features[workers.FeaturePermissionRequests] = workers.Unsupported
		p.caps.Features[workers.FeaturePermissionPause] = workers.Unsupported
	}
	f.deps.Registrations = append(f.deps.Registrations, Registration{
		Account: c.Account, Transport: t, Probe: p,
		Build: func(l workers.Launcher) (workers.Worker, error) {
			return &probe{id: p.id, caps: p.caps, launch: l}, nil
		},
	})
	f.probes[key{c.Account, t}] = p
}

func (f *fixture) service(t *testing.T) *Service {
	t.Helper()
	s, err := New(f.cfg, f.deps, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestResolveVerifiedAndPinnedWorkRoutes(t *testing.T) {
	pin := domain.WorkerRoute{Provider: string(workers.ProviderClaudeCode), Transport: string(headless), AccountRef: primary.Account, Model: primary.Model}
	tests := []struct {
		name        string
		change      func(*fixture)
		project     string
		pin         domain.WorkerRoute
		wantAccount string
		want        workers.Transport
		err         error
	}{
		{name: "prefers attested ACP", want: workers.ACP, wantAccount: primary.Account},
		{name: "per-project override replaces the default", project: "override", want: workers.ACP, wantAccount: other.Account},
		{name: "retry preserves headless even if ACP is now verified", pin: pin, want: headless, wantAccount: primary.Account},
		{name: "retry cannot launch the saved route in a different project", project: "override", pin: pin, err: workers.ErrConfigurationInvalid},
		{name: "unattested ACP is not probed", change: func(f *fixture) {
			f.cfg.Attestations = f.cfg.Attestations[1:]
		}, want: headless, wantAccount: primary.Account},
		{name: "unverified live ACP can use attested headless", change: func(f *fixture) {
			f.probes[key{primary.Account, workers.ACP}].caps.Verification = workers.Verification{}
		}, want: headless, wantAccount: primary.Account},
		{name: "pinned CLI upgrade fails closed", pin: pin, change: func(f *fixture) {
			p := f.probes[key{primary.Account, headless}]
			p.caps.Runtime.CLIVersion = "9.0.0"
			p.caps.Verification.Runtime = p.caps.Runtime
		}, err: workers.ErrTransportUnavailable},
		{name: "auth failure does not choose another transport or provider", change: func(f *fixture) {
			f.probes[key{primary.Account, workers.ACP}].caps.Authentication = workers.Unknown
		}, err: workers.ErrAuthenticationRequired},
		{name: "missing CLI does not choose another provider", change: func(f *fixture) {
			f.deps.Registrations = f.deps.Registrations[2:]
		}, err: workers.ErrProviderUnavailable},
		{name: "required permission mediation fails closed", change: func(f *fixture) {
			f.opts.RequirePermissionMediation = true
			delete(f.probes[key{primary.Account, workers.ACP}].caps.Features, workers.FeaturePermissionPause)
		}, err: workers.ErrCapabilityUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setup()
			if tt.change != nil {
				tt.change(f)
			}
			s := f.service(t)
			ctx := t.Context()
			r, err := s.Resolve(ctx, domain.Job{}, domain.Project{Name: tt.project},
				domain.Subtask{Spec: domain.PlanTask{SuggestedProvider: "opencode"}}, tt.pin)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("got %v, want %v", err, tt.err)
				}
				if f.probes[key{other.Account, workers.ACP}].calls != 0 {
					t.Fatal("failed selection probed an unapproved substitute")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sel, err := s.Select(ctx, r.Selection)
			if err != nil || sel.Transport != tt.want || string(sel.Capabilities.CredentialRef) != tt.wantAccount ||
				r.Sandbox.CredentialRef != tt.wantAccount || r.Selection.Policy.Role != workers.RoleDelegated {
				t.Fatalf("route = %+v, selection = %+v, err = %v", r, sel, err)
			}
			if tt.pin != (domain.WorkerRoute{}) && (workerRoute(sel) != tt.pin || len(f.quota.calls) != 0) {
				t.Fatal("retry changed route or made a reroute decision instead of deferring to dispatch hold checks")
			}
			if (tt.pin != (domain.WorkerRoute{}) || !s.attested(f.cfg.Accounts[0], workers.ACP)) &&
				f.probes[key{primary.Account, workers.ACP}].calls != 0 {
				t.Fatal("ACP was probed despite the pin or missing attestation")
			}
		})
	}
}

func TestQuotaAlternativeRequiresOrderedAuthorizationAndReadiness(t *testing.T) {
	alternate := quota.Route{Provider: other.Provider, AccountRef: other.Account, Model: other.Model}
	tests := []struct {
		name string
		d    quota.Decision
		edit func(*fixture)
		want string
	}{
		{"authorized alternative", quota.Decision{Action: quota.ActionReroute, Alternative: alternate}, nil, "other"},
		{"unknown reset not permission to reroute", quota.Decision{Action: quota.ActionBlock}, nil, "primary"},
		{"no native fallback allowed for a project override", quota.Decision{Action: quota.ActionReroute, Alternative: alternate},
			func(f *fixture) { f.cfg.Routes.Default.Implementer = []config.Candidate{primary} }, "primary"},
		{"no OpenCode quota fallback", quota.Decision{Action: quota.ActionReroute, Alternative: quota.Route{Provider: "opencode", AccountRef: "open"}}, nil, "primary"},
		{"alternative with active hold", quota.Decision{Action: quota.ActionReroute, Alternative: alternate},
			func(f *fixture) { f.quota.decisions[other.Account] = quota.Decision{Action: quota.ActionBlock} }, "primary"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setup()
			f.quota.decisions[primary.Account] = tt.d
			if tt.edit != nil {
				tt.edit(f)
			}
			sel, d, err := f.service(t).work(t.Context(), domain.Job{}, "", config.RoleImplementer, nil)
			if err != nil || string(sel.Capabilities.CredentialRef) != tt.want {
				t.Fatalf("selection = %+v, decision = %+v, err = %v", sel, d, err)
			}
			if tt.want == "other" && (!strings.Contains(sel.Reason, "quota alternative") || d.Action != quota.ActionProceed) {
				t.Fatalf("missing recorded quota alternative: %+v, %+v", sel, d)
			}
		})
	}
}

func TestOpenCodeRequiresExplicitUncoveredModel(t *testing.T) {
	f := setup()
	mapping := config.OpenCodeModel{RequestedModel: "uncovered", Model: "provider/model", Account: "open", Transport: "acp"}
	f.cfg.Routes.OpenCodeModels = []config.OpenCodeModel{mapping, {RequestedModel: primary.Model, Model: mapping.Model, Account: mapping.Account, Transport: mapping.Transport}}
	f.add(config.Candidate{Provider: "opencode", Model: mapping.Model, Account: mapping.Account}, workers.ACP)
	f.probes[key{primary.Account, workers.ACP}].caps.Authentication = workers.Unknown
	s := f.service(t)
	ctx := t.Context()
	for _, tt := range []struct {
		model string
		err   error
	}{
		{"uncovered", nil},
		{"unknown", workers.ErrCapabilityUnsupported},
		{"", workers.ErrConfigurationInvalid},
		{primary.Model, workers.ErrAuthenticationRequired},
	} {
		t.Run(tt.model, func(t *testing.T) {
			sel, err := s.SelectModel(ctx, domain.Job{}, domain.Project{}, config.RoleImplementer, tt.model)
			if tt.err != nil && errors.Is(err, tt.err) {
				return
			}
			if tt.err != nil || err != nil || sel.Provider != workers.ProviderOpenCode || sel.Model != mapping.Model {
				t.Fatalf("selected %+v, err = %v, want %v", sel, err, tt.err)
			}
		})
	}
	if calls := f.probes[key{mapping.Account, workers.ACP}].calls; calls != 1 {
		t.Fatalf("OpenCode was probed %d times, want one explicit request", calls)
	}
	if _, err := s.Select(ctx, workers.SelectionRequest{Model: "unmapped", CredentialRef: "open", UncoveredModels: map[string]bool{"unmapped": true}}); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("caller manufactured an approved mapping: %v", err)
	}
}

func TestChatReserveAndPlannerOverride(t *testing.T) {
	f := setup()
	f.cfg.Routes.Default.Chat = []config.Candidate{primary, other}
	f.cfg.Accounts[0].Concurrency = 1
	s := f.service(t)
	ctx := t.Context()
	chat, err := s.ChatTarget(ctx, domain.WorkspaceID{})
	if err != nil || chat.Request.WorkingDir != "/chat-scratch" || chat.Route.AccountRef != primary.Account || chat.Limits.Account != 1 {
		t.Fatalf("chat target = %+v, err = %v", chat, err)
	}
	r, err := s.Resolve(ctx, domain.Job{}, domain.Project{}, domain.Subtask{}, domain.WorkerRoute{})
	if err != nil || string(r.Selection.CredentialRef) != other.Account || r.SharedChatProvider || r.SharedChatAccount {
		t.Fatalf("work did not leave the sole shared slot to chat: %+v, err = %v", r, err)
	}
	p, err := s.Route(ctx, domain.Job{}, domain.Project{Name: "override"})
	if err != nil || p.Provider != workers.ProviderCodex || string(p.CredentialRef) != other.Account {
		t.Fatalf("planning ignored project override: %+v, err = %v", p, err)
	}
	f.quota.decisions[primary.Account] = quota.Decision{
		Action: quota.ActionReroute, Alternative: quota.Route{Provider: other.Provider, AccountRef: other.Account},
	}
	if _, err := s.ChatTarget(ctx, domain.WorkspaceID{}); !errors.Is(err, workers.ErrQuotaExhausted) {
		t.Fatalf("held chat route must not use a secondary: %v", err)
	}
	f.cfg.Routes.Default.Chat = nil
	if _, err := f.service(t).ChatTarget(ctx, domain.WorkspaceID{}); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("missing chat route must fail closed: %v", err)
	}
}

type reviewHost struct {
	validate.ReviewerHost
	selected         workers.Selection
	requireMediation bool
}

var errReviewStart = errors.New("stop after verifying review selection")

func (h *reviewHost) StartReview(_ context.Context, _ validate.CheckRun, sel workers.Selection, req workers.StartRequest) (workers.Session, func(context.Context) error, error) {
	h.selected = sel
	if req.CredentialRef != sel.Capabilities.CredentialRef || req.Policy.RequirePermissionMediation != h.requireMediation {
		return nil, nil, errors.New("review did not propagate selected credential account or policy")
	}
	return nil, nil, errReviewStart
}

func TestWorkspaceMediationAcrossRoles(t *testing.T) {
	for _, tt := range []struct {
		name      string
		candidate config.Candidate
		required  bool
		wantErr   error
	}{
		{name: "default allows headless", candidate: primary},
		{name: "required rejects headless", candidate: primary, required: true, wantErr: workers.ErrCapabilityUnsupported},
		{name: "required allows verified ACP", candidate: other, required: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := setup()
			f.cfg.Attestations = f.cfg.Attestations[1:] // no same-account ACP alternative for headless
			candidates := []config.Candidate{tt.candidate}
			f.cfg.Routes.Default = config.RoleRoutes{Planner: candidates, Implementer: candidates, Reviewer: candidates, Chat: candidates}
			f.opts.RequirePermissionMediation = tt.required
			s := f.service(t)
			ctx := t.Context()
			job, project := domain.Job{}, domain.Project{}
			wantTransport := workers.Transport(tt.candidate.Transport)
			check := func(role string, transport workers.Transport, required bool, err error) {
				t.Helper()
				if !errors.Is(err, tt.wantErr) || (err == nil && (transport != wantTransport || required != tt.required)) {
					t.Errorf("%s: transport=%q mediation=%t err=%v; want transport=%q mediation=%t err=%v",
						role, transport, required, err, wantTransport, tt.required, tt.wantErr)
				}
			}
			p, err := s.Route(ctx, job, project)
			check("planner", p.Transport, p.RequirePermissionMediation, err)
			r, err := s.Resolve(ctx, job, project, domain.Subtask{}, domain.WorkerRoute{})
			check("implementer", selectionTransport(r.Selection), r.Selection.Policy.RequirePermissionMediation, err)
			c, err := s.ChatTarget(ctx, domain.WorkspaceID{})
			check("chat", c.Request.Transport, c.Request.Policy.RequirePermissionMediation, err)
			h := &reviewHost{requireMediation: tt.required}
			out, err := s.Reviewer(h).Review(ctx, validate.ReviewInput{CheckRun: validate.CheckRun{Job: job, Project: project}})
			if tt.wantErr != nil {
				check("reviewer", out.Transport, false, err)
			} else if !errors.Is(err, errReviewStart) || h.selected.Transport != wantTransport {
				t.Errorf("reviewer: transport=%q err=%v", h.selected.Transport, err)
			}
		})
	}
}

func TestReviewerPrefersAvailableDifferentProvider(t *testing.T) {
	for _, tt := range []struct {
		name   string
		enable bool
		hold   bool
		want   workers.ProviderID
		reason string
	}{
		{"different provider preferred", true, false, workers.ProviderCodex, "different-provider reviewer"},
		{"held different provider uses primary", true, true, workers.ProviderClaudeCode, "distinct reviewer session"},
		{"diversity disabled", false, false, workers.ProviderClaudeCode, "verified ACP"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := setup()
			f.cfg.Routes.ReviewerDistinctProvider = tt.enable
			if tt.hold {
				f.quota.decisions[other.Account] = quota.Decision{Action: quota.ActionBlock}
			}
			host := &reviewHost{}
			r := f.service(t).Reviewer(host)
			out, err := r.Review(t.Context(), validate.ReviewInput{ImplementationProviders: []workers.ProviderID{workers.ProviderClaudeCode}})
			if !errors.Is(err, errReviewStart) || host.selected.Provider != tt.want || !strings.Contains(out.Reason, tt.reason) {
				t.Fatalf("review = %+v, host selection = %+v, err = %v", out, host.selected, err)
			}
		})
	}
}

type boxLauncher struct{ workers.Launcher }

func TestBindUsesOnlySuppliedSandboxLauncher(t *testing.T) {
	f := setup()
	box := ports.Sandbox{ID: "test-sandbox"}
	l := &boxLauncher{}
	var seen []ports.Sandbox
	f.deps.Launcher = func(box ports.Sandbox) workers.Launcher {
		seen = append(seen, box)
		return l
	}
	ctx := t.Context()
	s := f.service(t)
	route, err := s.Resolve(ctx, domain.Job{}, domain.Project{}, domain.Subtask{}, domain.WorkerRoute{})
	if err != nil {
		t.Fatal(err)
	}
	sel, err := s.Select(ctx, route.Selection)
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.Bind(ctx, sel, box)
	if err != nil || w == sel.Worker || w.(*probe).launch != l || !slices.Equal(seen, []ports.Sandbox{box}) {
		t.Fatalf("worker not rebound to selected sandbox: %v, %v", w, err)
	}
	if _, err := s.Bind(ctx, sel, ports.Sandbox{}); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("attribution missing: %v", err)
	}
	f.deps.Launcher = func(ports.Sandbox) workers.Launcher { return workers.LocalLauncher{} }
	if _, err := f.service(t).Bind(ctx, sel, box); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("host launcher permitted: %v", err)
	}
}
