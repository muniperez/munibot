// Package routing selects verified, operator-configured worker routes before
// startup. Session hosts own reservations, attribution, and cleanup.
package routing

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/policy"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// Registration supplies one account/transport adapter. Probe is configured
// for the account on the daemon and can also serve the trusted chat scratch.
// Build must construct that adapter using only the supplied sandbox launcher,
// with the sandbox's executable, probe directory, and credential paths.
type Registration struct {
	Account   string
	Transport workers.Transport
	Probe     workers.Worker
	Build     func(workers.Launcher) (workers.Worker, error)
}

type Quota interface {
	Decide(context.Context, quota.Request) (quota.Decision, error)
}

type Dependencies struct {
	Registrations []Registration
	Launcher      func(ports.Sandbox) workers.Launcher
	Quota         Quota
	Logger        *slog.Logger
}

// Options are trusted daemon settings, not job or plan inputs.
type Options struct {
	// RequirePermissionMediation applies the workspace policy to selection.
	RequirePermissionMediation bool

	WorkSandbox      ports.SandboxSpec
	WorkWorkingDir   string // Defaults to /workspace, the container checkout.
	WorkPolicy       policy.ProjectPolicy
	WorkLimits       workers.ResourceLimits
	WorkEnvAllowlist []string
	ChatWorkingDir   string // Absolute, dedicated scratch; provisioned by the caller.
	ChatLimits       workers.ResourceLimits
	ChatEnvAllowlist []string
	// ProviderConcurrency optionally supplies verified combined limits, keyed
	// by runtime provider ID. Otherwise use the largest attested, registered
	// account's limit (do not assume that accounts' limits are additive).
	ProviderConcurrency map[workers.ProviderID]int
}

type key struct {
	account   string
	transport workers.Transport
}

type adapter struct {
	registration Registration
	registry     *workers.Registry
}

type Service struct {
	cfg      config.Workers
	opts     Options
	deps     Dependencies
	adapters map[key]adapter
	provider map[workers.ProviderID]int
}

var (
	_ dispatch.Routing          = (*Service)(nil)
	_ dispatch.Selector         = (*Service)(nil)
	_ chat.Router               = (*Service)(nil)
	_ validate.ReviewerSelector = (*Service)(nil)
)

// New takes validated config and creates an account/transport-scoped registry
// for each adapter. A missing registration remains an unavailable route;
// construction never runs provider processes.
func New(cfg config.Workers, deps Dependencies, opts Options) (*Service, error) {
	if deps.Quota == nil {
		return nil, bad("routing requires a quota service")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if opts.WorkWorkingDir == "" {
		opts.WorkWorkingDir = "/workspace"
	}
	if !cleanAbsolute(opts.WorkWorkingDir) || (opts.ChatWorkingDir != "" && !cleanAbsolute(opts.ChatWorkingDir)) {
		return nil, bad("routing working directories must be clean absolute paths")
	}
	s := &Service{cfg: cfg, opts: opts, deps: deps, adapters: make(map[key]adapter), provider: make(map[workers.ProviderID]int)}
	for _, reg := range deps.Registrations {
		account, ok := cfg.Account(reg.Account)
		if !ok || reg.Probe == nil || reg.Probe.ID() != providerID(account.Provider) {
			return nil, bad("adapter registration does not match a configured provider account")
		}
		k := key{reg.Account, reg.Transport}
		if _, exists := s.adapters[k]; exists {
			return nil, bad("duplicate adapter for an account and transport")
		}
		registry, err := singleRegistry(reg.Transport, reg.Probe)
		if err != nil {
			return nil, err
		}
		s.adapters[k] = adapter{reg, registry}
		if s.attested(account, reg.Transport) {
			id := reg.Probe.ID()
			s.provider[id] = max(s.provider[id], account.Concurrency)
		}
	}
	for id, limit := range opts.ProviderConcurrency {
		if limit <= 0 {
			return nil, bad("verified provider concurrency must be positive")
		}
		s.provider[id] = limit
	}
	return s, nil
}

func cleanAbsolute(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

func providerID(id string) workers.ProviderID {
	if id == "claude" {
		return workers.ProviderClaudeCode
	}
	return workers.ProviderID(id)
}

func singleRegistry(t workers.Transport, w workers.Worker) (*workers.Registry, error) {
	return workers.NewRegistry(workers.Registration{Transport: t, Worker: w})
}

func bad(message string) *workers.Error {
	return &workers.Error{Kind: workers.ErrConfigurationInvalid, Diagnostic: message}
}

func routeError(kind workers.ErrorKind, id workers.ProviderID, t workers.Transport, why string) *workers.Error {
	return &workers.Error{Kind: kind, Provider: id, Transport: t, Diagnostic: why}
}

func missing(role string) error {
	return domain.Permanent(domain.KindFailedPrecondition, "route_not_configured", role+" route is not configured", bad("configure a route for the role"))
}

func (s *Service) attested(a config.Account, t workers.Transport) bool {
	for _, at := range s.cfg.Attestations {
		if at.Provider == a.Provider && at.Account == a.ID && at.Version == a.Version &&
			at.Transport == string(t) && !at.VerifiedTime().IsZero() && len(at.Claims) > 0 {
			return true
		}
	}
	return false
}

func request(id workers.ProviderID, model string, a workers.CredentialRef, t workers.Transport, p workers.PolicyContext) workers.SelectionRequest {
	req := workers.SelectionRequest{Provider: id, Model: model, CredentialRef: a, Policy: p}
	if t != workers.ACP {
		req.Headless = t
	}
	if id == workers.ProviderOpenCode {
		req.Provider = ""
		req.UncoveredModels = map[string]bool{model: true}
	}
	return req
}

func selectionTransport(req workers.SelectionRequest) workers.Transport {
	if req.Headless != "" {
		return req.Headless
	}
	return workers.ACP
}

func (s *Service) exact(ctx context.Context, req workers.SelectionRequest) (workers.Selection, error) {
	if err := ctx.Err(); err != nil {
		return workers.Selection{}, err
	}
	id, transport := req.Provider, selectionTransport(req)
	if id == "" && req.UncoveredModels[req.Model] {
		id = workers.ProviderOpenCode
		if !s.mapped(req.Model, string(req.CredentialRef), transport) {
			return workers.Selection{}, bad("OpenCode model, account and transport must be explicitly mapped")
		}
	}
	account, ok := s.cfg.Account(string(req.CredentialRef))
	if !ok || account.Version == "" || id == "" || id != providerID(account.Provider) {
		return workers.Selection{}, routeError(workers.ErrProviderUnavailable, id, transport, "configure the selected provider account and its pinned CLI")
	}
	if !s.attested(account, transport) {
		return workers.Selection{}, routeError(workers.ErrTransportUnavailable, id, transport, "selected account, version and transport are not attested")
	}
	a, ok := s.adapters[key{account.ID, transport}]
	if !ok {
		for k := range s.adapters {
			if k.account == account.ID {
				return workers.Selection{}, routeError(workers.ErrTransportUnavailable, id, transport, "no adapter registered for the selected transport")
			}
		}
		return workers.Selection{}, routeError(workers.ErrProviderUnavailable, id, transport, "install and register the pinned CLI for the selected account")
	}
	sel, err := a.registry.Select(ctx, req)
	if err != nil {
		return sel, err
	}
	if sel.Capabilities.Runtime.CLIVersion != account.Version {
		return workers.Selection{}, routeError(workers.ErrTransportUnavailable, id, transport, "installed CLI version does not match the account's pinned version")
	}
	if id == workers.ProviderOpenCode && sel.Model != req.Model {
		return workers.Selection{}, routeError(workers.ErrCapabilityUnsupported, id, transport, "OpenCode mapping must name the exact model ID")
	}
	if transport != workers.ACP {
		sel.Reason = "verified configured headless transport"
		if id == workers.ProviderOpenCode {
			sel.Reason = "explicitly uncovered model; " + sel.Reason
		}
	}
	return sel, nil
}

// Select verifies exactly the transport encoded by the routing service in a
// dispatch request. It does not negotiate again (which could change a pin or
// substitute ACP between resolution and dispatch's quota/capacity checks).
func (s *Service) Select(ctx context.Context, req workers.SelectionRequest) (workers.Selection, error) {
	if req.Model == "" {
		return workers.Selection{}, bad("resolved selection requires a model")
	}
	sel, err := s.exact(ctx, req)
	if err == nil && sel.Model != req.Model {
		return workers.Selection{}, routeError(workers.ErrCapabilityUnsupported, sel.Provider, sel.Transport, "verification would change the resolved model")
	}
	return sel, err
}

// SelectPinned verifies the exact previously selected worker identity.
func (s *Service) SelectPinned(ctx context.Context, route domain.WorkerRoute, p workers.PolicyContext) (workers.Selection, error) {
	if route.Provider == "" || route.AccountRef == "" || route.Transport == "" || route.Model == "" {
		return workers.Selection{}, bad("a pinned route requires provider, account, model and transport")
	}
	sel, err := s.exact(ctx, request(providerID(route.Provider), route.Model, workers.CredentialRef(route.AccountRef), workers.Transport(route.Transport), p))
	if err == nil && workerRoute(sel) != route {
		return workers.Selection{}, bad("verification would change the pinned route")
	}
	return sel, err
}

func workerRoute(s workers.Selection) domain.WorkerRoute {
	return domain.WorkerRoute{Provider: string(s.Provider), Transport: string(s.Transport), Model: s.Model, AccountRef: string(s.Capabilities.CredentialRef)}
}

// Bind reconstructs the adapter for the allocated sandbox. There is no
// fallback to the daemon probe worker or to a host launcher.
func (s *Service) Bind(ctx context.Context, sel workers.Selection, box ports.Sandbox) (workers.Worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	route := workerRoute(sel)
	account, ok := s.cfg.Account(route.AccountRef)
	a, found := s.adapters[key{route.AccountRef, sel.Transport}]
	if box.ID == "" || !ok || providerID(account.Provider) != sel.Provider || !found ||
		!s.attested(account, sel.Transport) || sel.Capabilities.Runtime.CLIVersion != account.Version ||
		s.deps.Launcher == nil || a.registration.Build == nil {
		return nil, bad("selected account and attributed sandbox require a sandbox adapter and launcher")
	}
	launcher := s.deps.Launcher(box)
	switch launcher.(type) {
	case nil, workers.LocalLauncher, *workers.LocalLauncher:
		return nil, bad("worker launcher must be sandbox-bound")
	}
	w, err := a.registration.Build(launcher)
	if err != nil {
		return nil, err
	}
	if w == nil || w.ID() != sel.Provider {
		return nil, bad("sandbox adapter does not match the selected provider")
	}
	return w, nil
}

func (s *Service) candidate(ctx context.Context, c config.Candidate, p workers.PolicyContext) (workers.Selection, error) {
	id, account := providerID(c.Provider), workers.CredentialRef(c.Account)
	t := workers.Transport(c.Transport)
	if t == "" || id == "" || c.Model == "" {
		return workers.Selection{}, bad("route requires explicit provider, model, transport and account")
	}
	sel, err := s.exact(ctx, request(id, c.Model, account, workers.ACP, p))
	if t == workers.ACP || err == nil {
		return sel, err
	}
	if !errors.Is(err, workers.ErrTransportUnavailable) {
		return sel, err
	}
	sel, err = s.exact(ctx, request(id, c.Model, account, t, p))
	if err == nil {
		sel.Reason += "; ACP unavailable"
	}
	return sel, err
}
