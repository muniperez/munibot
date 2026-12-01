package routing

import (
	"context"
	"errors"
	"slices"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/planner"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

func (s *Service) workerPolicy(role string, approval domain.ApprovalPolicy) workers.PolicyContext {
	p := workers.PolicyContext{Role: workers.RoleManager, ApprovalMode: workers.ApprovalMode(approval), RequirePermissionMediation: s.opts.RequirePermissionMediation}
	if role == config.RoleImplementer {
		p.Role = workers.RoleDelegated
	}
	return p
}

func (s *Service) combined(route domain.WorkerRoute) (provider, account int, sharedProvider, sharedAccount bool) {
	a, _ := s.cfg.Account(route.AccountRef)
	provider, account = s.provider[providerID(route.Provider)], a.Concurrency
	chatRoutes := s.cfg.Routes.Default.Chat
	if len(chatRoutes) != 0 {
		sharedProvider = providerID(chatRoutes[0].Provider) == providerID(route.Provider)
		sharedAccount = sharedProvider && chatRoutes[0].Account == route.AccountRef
	}
	return
}

// WorkLimits computes the same per-scope caps dispatch uses, including the
// configured chat reservation even when no chat worker is currently running.
func (s *Service) WorkLimits(route domain.WorkerRoute) (ports.SlotLimits, error) {
	provider, account, sharedProvider, sharedAccount := s.combined(route)
	work, chatPool := s.cfg.Capacity.Work, s.cfg.Capacity.Chat
	if sharedProvider {
		provider -= min(chatPool.Global, chatPool.Provider)
	}
	if sharedAccount {
		account -= min(chatPool.Global, chatPool.Provider, chatPool.Account)
	}
	limits := ports.SlotLimits{Global: work.Global, Workspace: work.Workspace, Provider: min(work.Provider, provider), Account: min(work.Account, account)}
	if min(limits.Global, limits.Workspace, limits.Provider, limits.Account) <= 0 {
		return limits, bad("no verified work capacity after reserving chat slots")
	}
	return limits, nil
}

// Resolve ignores untrusted plan hints: v1 route configuration has no opt-in
// for honoring a plan suggestion over the configured primary.
func (s *Service) Resolve(ctx context.Context, job domain.Job, project domain.Project, _ domain.Subtask, pin domain.WorkerRoute) (dispatch.Route, error) {
	p := s.workerPolicy(config.RoleImplementer, job.Policy.Approval)
	var sel workers.Selection
	var err error
	if pin != (domain.WorkerRoute{}) {
		sel, err = s.retry(ctx, project.Name, pin, p)
		if err == nil {
			_, err = s.WorkLimits(pin)
		}
	} else {
		sel, _, err = s.work(ctx, job, project.Name, config.RoleImplementer, nil)
	}
	if err != nil {
		return dispatch.Route{}, err
	}
	s.record(ctx, job, config.RoleImplementer, sel)
	route := workerRoute(sel)
	provider, account, sharedProvider, sharedAccount := s.combined(route)
	box := s.opts.WorkSandbox
	box.Provider, box.CredentialRef = route.Provider, route.AccountRef
	box.AllowedHosts = slices.Clone(box.AllowedHosts)
	return dispatch.Route{
		Selection:        request(sel.Provider, sel.Model, sel.Capabilities.CredentialRef, sel.Transport, p),
		VerifiedProvider: provider, VerifiedAccount: account,
		SharedChatProvider: sharedProvider, SharedChatAccount: sharedAccount,
		Sandbox: box, WorkingDir: s.opts.WorkWorkingDir, Policy: s.opts.WorkPolicy,
		Limits: s.opts.WorkLimits, EnvAllowlist: slices.Clone(s.opts.WorkEnvAllowlist),
	}, nil
}

func (s *Service) retry(ctx context.Context, project string, pin domain.WorkerRoute, p workers.PolicyContext) (workers.Selection, error) {
	if pin.Provider == "" || pin.Transport == "" || pin.Model == "" || pin.AccountRef == "" {
		return workers.Selection{}, bad("retry requires a complete pinned route")
	}
	id, t := providerID(pin.Provider), workers.Transport(pin.Transport)
	if id == workers.ProviderOpenCode {
		return s.SelectPinned(ctx, pin, p)
	}
	for _, c := range s.cfg.Routes.For(project, config.RoleImplementer) {
		if providerID(c.Provider) != id || c.Account != pin.AccountRef || (t != workers.ACP && string(t) != c.Transport) {
			continue
		}
		sel, err := s.exact(ctx, request(id, c.Model, workers.CredentialRef(c.Account), t, p))
		if err == nil && workerRoute(sel) == pin {
			sel.Reason = "pinned retry; " + sel.Reason
			return sel, nil
		}
		if c.Model == pin.Model && err != nil {
			return sel, err
		}
	}
	return workers.Selection{}, bad("pinned retry is no longer authorized by a matching route")
}

// Route resolves the route half of pipeline.PlanningHost. The planning host
// can use SelectPinned to obtain exactly this worker, then Bind to isolate it.
func (s *Service) Route(ctx context.Context, job domain.Job, project domain.Project) (planner.Route, error) {
	sel, _, err := s.work(ctx, job, project.Name, config.RolePlanner, nil)
	if err != nil {
		return planner.Route{}, err
	}
	s.record(ctx, job, config.RolePlanner, sel)
	return planner.Route{
		Provider: sel.Provider, Transport: sel.Transport, Model: sel.Model, CredentialRef: sel.Capabilities.CredentialRef,
		RequirePermissionMediation: s.opts.RequirePermissionMediation,
	}, nil
}

func (s *Service) record(ctx context.Context, job domain.Job, role string, sel workers.Selection) {
	s.deps.Logger.InfoContext(ctx, "resolved worker route",
		"workspace_id", job.WorkspaceID, "job_id", job.ID, "role", role, "provider", sel.Provider,
		"transport", sel.Transport, "model", sel.Model, "account", sel.Capabilities.CredentialRef, "reason", sel.Reason)
}

func (s *Service) decide(ctx context.Context, own domain.Ownership, role string, sel workers.Selection) (quota.Decision, error) {
	r := workerRoute(sel)
	d, err := s.deps.Quota.Decide(ctx, quota.Request{
		Ownership: own, Provider: r.Provider, AccountRef: r.AccountRef, Model: r.Model, Role: role,
	})
	if err != nil {
		return quota.Decision{}, domain.Transient(domain.KindUnavailable, "quota_check_unavailable", "could not check worker quota", err)
	}
	switch d.Action {
	case quota.ActionProceed, quota.ActionWait, quota.ActionBlock, quota.ActionReroute:
		return d, nil
	default:
		return quota.Decision{}, bad("unexpected selection-time quota decision")
	}
}

func (s *Service) work(ctx context.Context, job domain.Job, project, role string, used []workers.ProviderID) (workers.Selection, quota.Decision, error) {
	cs := s.cfg.Routes.For(project, role)
	if len(cs) == 0 {
		return workers.Selection{}, quota.Decision{}, missing(role)
	}
	p := s.workerPolicy(role, job.Policy.Approval)
	if role == config.RoleReviewer && s.cfg.Routes.ReviewerDistinctProvider && len(used) != 0 {
		for _, c := range cs {
			if slices.Contains(used, providerID(c.Provider)) {
				continue
			}
			sel, err := s.nativeCandidate(ctx, c, p)
			if err != nil {
				if ctx.Err() != nil {
					return workers.Selection{}, quota.Decision{}, ctx.Err()
				}
				continue
			}
			if _, err := s.WorkLimits(workerRoute(sel)); err != nil {
				continue
			}
			d, err := s.decide(ctx, job.Ownership, role, sel)
			if err != nil {
				return workers.Selection{}, d, err
			}
			if d.Action == quota.ActionProceed {
				sel.Reason = "verified different-provider reviewer; " + sel.Reason
				return sel, d, nil
			}
		}
	}

	for i, c := range cs {
		sel, err := s.nativeCandidate(ctx, c, p)
		if err != nil {
			// A broken requested provider, model, or login is not permission
			// to silently substitute a different worker.
			if i != 0 && ctx.Err() == nil {
				continue
			}
			return sel, quota.Decision{}, err
		}
		if _, err := s.WorkLimits(workerRoute(sel)); err != nil {
			continue
		}
		d, err := s.decide(ctx, job.Ownership, role, sel)
		if err != nil {
			return sel, d, err
		}
		if i != 0 {
			sel.Reason = "configured capacity alternative; " + sel.Reason
		}
		if d.Action == quota.ActionReroute {
			return s.quotaAlternative(ctx, job, role, p, cs[i+1:], sel, d)
		}
		if role == config.RoleReviewer && len(used) != 0 && s.cfg.Routes.ReviewerDistinctProvider {
			sel.Reason = "no eligible different-provider route; distinct reviewer session; " + sel.Reason
		}
		return sel, d, nil
	}
	return workers.Selection{}, quota.Decision{}, bad("configured routes have no verified work capacity")
}

func (s *Service) nativeCandidate(ctx context.Context, c config.Candidate, p workers.PolicyContext) (workers.Selection, error) {
	if providerID(c.Provider) == workers.ProviderOpenCode {
		return workers.Selection{}, bad("OpenCode is not a native route candidate")
	}
	return s.candidate(ctx, c, p)
}

func (s *Service) quotaAlternative(ctx context.Context, job domain.Job, role string, p workers.PolicyContext, candidates []config.Candidate, primary workers.Selection, hold quota.Decision) (workers.Selection, quota.Decision, error) {
	alt := hold.Alternative
	id := providerID(alt.Provider)
	if id == workers.ProviderOpenCode || (primary.Provider == id && string(primary.Capabilities.CredentialRef) == alt.AccountRef) {
		return primary, hold, nil
	}
	for _, c := range candidates {
		if providerID(c.Provider) != id || c.Account != alt.AccountRef {
			continue
		}
		sel, err := s.nativeCandidate(ctx, c, p)
		if err != nil {
			if ctx.Err() != nil {
				return sel, quota.Decision{}, ctx.Err()
			}
			continue
		}
		if alt.Model != "" && alt.Model != sel.Model && alt.Model != c.Model {
			continue
		}
		if _, err := s.WorkLimits(workerRoute(sel)); err != nil {
			continue
		}
		d, err := s.decide(ctx, job.Ownership, role, sel)
		if err != nil {
			return sel, d, err
		}
		if d.Action == quota.ActionProceed {
			sel.Reason = "configured quota alternative; " + sel.Reason
			s.deps.Logger.InfoContext(ctx, "authorized worker quota reroute", "workspace_id", job.WorkspaceID,
				"job_id", job.ID, "role", role, "from", workerRoute(primary), "to", workerRoute(sel))
			return sel, d, nil
		}
	}
	return primary, hold, nil
}

// ChatTarget selects only the workspace's primary chat route. The chat
// interface has no project (and deliberately has no fallback).
func (s *Service) ChatTarget(ctx context.Context, ws domain.WorkspaceID) (chat.Target, error) {
	cs := s.cfg.Routes.For("", config.RoleChat)
	if len(cs) == 0 {
		return chat.Target{}, missing(config.RoleChat)
	}
	if s.opts.ChatWorkingDir == "" {
		return chat.Target{}, bad("chat requires an isolated scratch working directory")
	}
	p := s.workerPolicy(config.RoleChat, domain.PolicyNone)
	sel, err := s.nativeCandidate(ctx, cs[0], p)
	if err != nil {
		return chat.Target{}, err
	}
	d, err := s.decide(ctx, domain.Ownership{WorkspaceID: ws}, config.RoleChat, sel)
	if err != nil {
		return chat.Target{}, err
	}
	if d.Action != quota.ActionProceed {
		return chat.Target{}, routeError(workers.ErrQuotaExhausted, sel.Provider, sel.Transport, "configured chat route is held")
	}
	r := workerRoute(sel)
	provider, account, _, _ := s.combined(r)
	pool := s.cfg.Capacity.Chat
	limits := ports.SlotLimits{Global: pool.Global, Workspace: pool.Workspace, Provider: min(pool.Provider, provider), Account: min(pool.Account, account)}
	if min(limits.Global, limits.Workspace, limits.Provider, limits.Account) <= 0 {
		return chat.Target{}, bad("no verified chat capacity")
	}
	return chat.Target{
		Worker: sel.Worker, Route: r, Limits: limits,
		Request: workers.StartRequest{
			Provider: sel.Provider, Transport: sel.Transport, Model: sel.Model, CredentialRef: sel.Capabilities.CredentialRef,
			WorkingDir: s.opts.ChatWorkingDir, EnvAllowlist: slices.Clone(s.opts.ChatEnvAllowlist), Limits: s.opts.ChatLimits,
			Policy: p,
		},
	}, nil
}

// Reviewer wraps the existing review runner with project and implementation
// context, which the bare ReviewerSelector.Select signature cannot carry.
func (s *Service) Reviewer(host validate.ReviewerHost) validate.Reviewer {
	return reviewer{s, host}
}

type reviewer struct {
	s    *Service
	host validate.ReviewerHost
}

type fixedSelection struct{ workers.Selection }

func (f fixedSelection) Select(context.Context, workers.SelectionRequest) (workers.Selection, error) {
	return f.Selection, nil
}

func (r reviewer) Review(ctx context.Context, in validate.ReviewInput) (validate.ReviewOutput, error) {
	sel, d, err := r.s.work(ctx, in.Job, in.Project.Name, config.RoleReviewer, in.ImplementationProviders)
	if err != nil {
		return validate.ReviewOutput{}, err
	}
	if d.Action != quota.ActionProceed {
		return validate.ReviewOutput{}, &pipeline.Hold{Until: d.EligibleAt}
	}
	r.s.record(ctx, in.Job, config.RoleReviewer, sel)
	p := r.s.workerPolicy(config.RoleReviewer, in.Job.Policy.Approval)
	impl := validate.RouteReviewer{
		Registry: fixedSelection{sel}, Host: r.host, Limits: r.s.opts.WorkLimits,
		Primary: request(sel.Provider, sel.Model, sel.Capabilities.CredentialRef, sel.Transport, p),
	}
	out, err := impl.Review(ctx, in)
	if out.Provider != "" {
		out.Reason = sel.Reason
	}
	return out, err
}

// SelectModel selects an explicitly requested, operator-authorized model. It
// never treats native failure as permission to use OpenCode. V1 plan hints
// carry provider IDs only; callers may not pass those as requested models.
func (s *Service) SelectModel(ctx context.Context, job domain.Job, project domain.Project, role, model string) (workers.Selection, error) {
	if role != config.RoleImplementer && role != config.RolePlanner && role != config.RoleReviewer {
		return workers.Selection{}, bad("explicit models require a work role")
	}
	if model == "" {
		return workers.Selection{}, bad("an explicitly requested model is required")
	}
	p := s.workerPolicy(role, job.Policy.Approval)
	var chosen config.Candidate
	for _, c := range s.cfg.Routes.For(project.Name, role) {
		if c.Model == model {
			chosen = c
			break
		}
	}
	var (
		sel workers.Selection
		err error
	)
	if chosen.Provider != "" {
		sel, err = s.nativeCandidate(ctx, chosen, p)
	} else if m, ok := s.cfg.Routes.OpenCodeFor(model); ok && !s.nativeModel(model) && !s.nativeModel(m.Model) {
		sel, err = s.candidate(ctx, config.Candidate{Provider: string(workers.ProviderOpenCode), Transport: m.Transport, Account: m.Account, Model: m.Model}, p)
	} else {
		return sel, routeError(workers.ErrCapabilityUnsupported, "", "", "no route is configured for the requested model")
	}
	if err != nil {
		return sel, err
	}
	if _, err := s.WorkLimits(workerRoute(sel)); err != nil {
		return sel, err
	}
	d, err := s.decide(ctx, job.Ownership, role, sel)
	if err != nil {
		return sel, err
	}
	if d.Action != quota.ActionProceed {
		return sel, errors.Join(routeError(workers.ErrQuotaExhausted, sel.Provider, sel.Transport, "requested model route is held"), &pipeline.Hold{Until: d.EligibleAt})
	}
	sel.RequestedModel = model
	s.record(ctx, job, role, sel)
	return sel, nil
}

func (s *Service) nativeModel(model string) bool {
	hasModel := func(routes config.RoleRoutes) bool {
		for _, role := range config.Roles {
			for _, c := range routes.For(role) {
				if c.Model == model && providerID(c.Provider) != workers.ProviderOpenCode {
					return true
				}
			}
		}
		return false
	}
	if hasModel(s.cfg.Routes.Default) {
		return true
	}
	for _, routes := range s.cfg.Routes.Projects {
		if hasModel(routes) {
			return true
		}
	}
	return false
}

func (s *Service) mapped(model, account string, t workers.Transport) bool {
	for _, m := range s.cfg.Routes.OpenCodeModels {
		actual := m.Model
		if actual == "" {
			actual = m.RequestedModel
		}
		if model != "" && actual == model && m.Account == account &&
			(t == workers.ACP || string(t) == m.Transport) && !s.nativeModel(m.RequestedModel) && !s.nativeModel(actual) {
			return true
		}
	}
	return false
}
