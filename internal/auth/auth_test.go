package auth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/auth"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type env struct {
	ctx    context.Context
	store  *portstest.Store
	ids    *portstest.IDs
	ws     domain.WorkspaceID
	policy *auth.Policy
	res    *auth.Resolver
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clock := portstest.NewClock(t0)
	e := &env{ctx: context.Background(), ids: &portstest.IDs{}, store: portstest.NewStore(clock)}
	e.ws = ports.NewID[domain.WorkspaceID](e.ids)
	owner := e.user(t, domain.RoleOwner)
	if err := e.store.CreateWorkspace(e.ctx, domain.Workspace{ID: e.ws, Name: "w", CreatedByUserID: owner}); err != nil {
		t.Fatal(err)
	}
	// Re-put the owner membership now that the workspace exists.
	if err := e.store.PutMembership(e.ctx, domain.Membership{WorkspaceID: e.ws, UserID: owner, Role: domain.RoleOwner}); err != nil {
		t.Fatal(err)
	}
	e.policy = &auth.Policy{Users: e.store, Memberships: e.store, Audit: e.store, Clock: clock, IDs: e.ids}
	e.res = &auth.Resolver{Principals: e.store, Users: e.store, Audit: e.store, Clock: clock, IDs: e.ids}
	return e
}

// user creates an active user; a membership is added only for a non-empty role
// once the workspace exists (see newEnv).
func (e *env) user(t *testing.T, role domain.Role) domain.UserID {
	t.Helper()
	id := ports.NewID[domain.UserID](e.ids)
	if err := e.store.CreateUser(e.ctx, domain.User{ID: id, CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if role != "" {
		if _, err := e.store.GetWorkspace(e.ctx, e.ws); err == nil {
			if err := e.store.PutMembership(e.ctx, domain.Membership{WorkspaceID: e.ws, UserID: id, Role: role}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return id
}

var allActions = []domain.Action{
	domain.ActionRead, domain.ActionChat, domain.ActionSubmitWork, domain.ActionCancelJob,
	domain.ActionRetryJob, auth.ActionInspectJob, domain.ActionDecideGate, domain.ActionPublish,
	domain.ActionConfigureWorkspace, domain.ActionManageMembers, domain.ActionTransferOwnership,
}

func TestRoleMatrix(t *testing.T) {
	e := newEnv(t)
	operator := map[domain.Action]bool{
		domain.ActionRead: true, domain.ActionChat: true, domain.ActionSubmitWork: true,
		domain.ActionCancelJob: true, domain.ActionRetryJob: true, auth.ActionInspectJob: true, domain.ActionDecideGate: true,
		domain.ActionPublish: true,
	}
	viewer := map[domain.Action]bool{domain.ActionRead: true}
	cases := map[domain.Role]func(domain.Action) bool{
		domain.RoleOwner:    func(domain.Action) bool { return true },
		domain.RoleOperator: func(a domain.Action) bool { return operator[a] },
		domain.RoleViewer:   func(a domain.Action) bool { return viewer[a] },
	}
	for role, want := range cases {
		uid := e.user(t, role)
		for _, a := range allActions {
			err := e.policy.Authorize(e.ctx, ports.AuthzRequest{UserID: uid, WorkspaceID: e.ws, Action: a})
			if want(a) && err != nil {
				t.Errorf("%s %s: want allow, got %v", role, a, err)
			}
			if !want(a) && !errors.Is(err, domain.ErrPermissionDenied) {
				t.Errorf("%s %s: want deny, got %v", role, a, err)
			}
		}
	}
}

func TestFailClosed(t *testing.T) {
	e := newEnv(t)
	operator := e.user(t, domain.RoleOperator)
	stranger := e.user(t, "")
	revoked := e.user(t, domain.RoleOwner)
	if err := e.store.PutMembership(e.ctx, domain.Membership{WorkspaceID: e.ws, UserID: revoked, Role: domain.RoleOwner, RevokedAt: t0}); err != nil {
		t.Fatal(err)
	}
	otherWS := ports.NewID[domain.WorkspaceID](e.ids)

	cases := map[string]ports.AuthzRequest{
		"unknown action":     {UserID: operator, WorkspaceID: e.ws, Action: "secret.read"},
		"empty action":       {UserID: operator, WorkspaceID: e.ws},
		"no membership":      {UserID: stranger, WorkspaceID: e.ws, Action: domain.ActionRead},
		"revoked membership": {UserID: revoked, WorkspaceID: e.ws, Action: domain.ActionRead},
		"other workspace":    {UserID: operator, WorkspaceID: otherWS, Action: domain.ActionRead},
		"zero workspace":     {UserID: operator, Action: domain.ActionRead},
		"zero user":          {WorkspaceID: e.ws, Action: domain.ActionRead},
		"unknown user":       {UserID: ports.NewID[domain.UserID](e.ids), WorkspaceID: e.ws, Action: domain.ActionRead},
	}
	for name, req := range cases {
		if err := e.policy.Authorize(e.ctx, req); !errors.Is(err, domain.ErrPermissionDenied) {
			t.Errorf("%s: want permission denied, got %v", name, err)
		}
	}
}

type failingMemberships struct{ ports.MembershipRepository }

func (failingMemberships) GetMembership(context.Context, domain.WorkspaceID, domain.UserID) (domain.Membership, error) {
	return domain.Membership{}, errors.New("db down")
}

type failingAudit struct{ ports.AuditRepository }

func (failingAudit) AppendAudit(context.Context, domain.AuditEvent) error {
	return errors.New("audit down")
}

func TestUnavailableAndAuditFailure(t *testing.T) {
	e := newEnv(t)
	op := e.user(t, domain.RoleOperator)

	p := *e.policy
	p.Memberships = failingMemberships{e.store}
	err := p.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionRead})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("store outage: want unavailable, got %v", err)
	}

	p = *e.policy
	p.Audit = failingAudit{e.store}
	err = p.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionPublish})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("unaudited sensitive allow: want unavailable, got %v", err)
	}
	if err := p.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionRead}); err != nil {
		t.Fatalf("read needs no audit: %v", err)
	}
	err = p.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionManageMembers})
	if !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("denial stays denial when audit fails: %v", err)
	}
}

func TestAuditRecords(t *testing.T) {
	e := newEnv(t)
	op := e.user(t, domain.RoleOperator)
	src := domain.SourceRef{Source: domain.SourceGitHub, Key: "k"}
	_ = e.policy.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionRead})
	_ = e.policy.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionCancelJob, TargetType: "job", TargetID: "j1", Source: src})
	_ = e.policy.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionManageMembers})

	evs, err := e.store.ListAudit(e.ctx, e.ws, ports.AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("want 2 audit events (no read), got %d: %+v", len(evs), evs)
	}
	deny, allow := evs[0], evs[1]
	if deny.Decision != domain.DecisionDeny || deny.ReasonCode != auth.ReasonRoleDenied || deny.ActorUserID != op {
		t.Errorf("deny event: %+v", deny)
	}
	if allow.Decision != domain.DecisionAllow || allow.TargetID != "j1" || allow.Source != src || !allow.OccurredAt.Equal(t0) {
		t.Errorf("allow event: %+v", allow)
	}
}

func TestResolvePrincipal(t *testing.T) {
	e := newEnv(t)
	uid := e.user(t, domain.RoleOperator)
	mk := func(provider domain.Provider, subject string, disabled bool) {
		p := domain.Principal{ID: ports.NewID[domain.PrincipalID](e.ids), UserID: uid, Provider: provider, ExternalSubject: subject, LoginName: "alice"}
		if disabled {
			p.DisabledAt = t0
		}
		if err := e.store.CreatePrincipal(e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	mk(domain.ProviderTailscale, "ts-1", false)
	mk(domain.ProviderDiscord, "d-1", true)

	rp, err := e.res.ResolvePrincipal(e.ctx, domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "ts-1", LoginName: "mallory"})
	if err != nil || rp.User.ID != uid {
		t.Fatalf("resolve: %v %+v", err, rp)
	}

	denied := []domain.ExternalIdentity{
		{Provider: domain.ProviderTailscale, Subject: "TS-1"},
		{Provider: domain.ProviderGitHub, Subject: "ts-1"},
		{Provider: domain.ProviderDiscord, Subject: "d-1"},
		{Provider: domain.ProviderTailscale, Subject: "nobody", LoginName: "alice"},
	}
	for _, id := range denied {
		if _, err := e.res.ResolvePrincipal(e.ctx, id); !errors.Is(err, domain.ErrPermissionDenied) {
			t.Errorf("%+v: want denied, got %v", id, err)
		}
	}
	if _, err := e.res.ResolvePrincipal(e.ctx, domain.ExternalIdentity{}); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Errorf("empty identity: %v", err)
	}
}

func TestResolveDisabledUserAndOutage(t *testing.T) {
	e := newEnv(t)
	uid := ports.NewID[domain.UserID](e.ids)
	if err := e.store.CreateUser(e.ctx, domain.User{ID: uid, DisabledAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreatePrincipal(e.ctx, domain.Principal{ID: ports.NewID[domain.PrincipalID](e.ids), UserID: uid, Provider: domain.ProviderTailscale, ExternalSubject: "s"}); err != nil {
		t.Fatal(err)
	}
	id := domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "s"}
	if _, err := e.res.ResolvePrincipal(e.ctx, id); !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("disabled user: %v", err)
	}
	r := *e.res
	r.Principals = downPrincipals{e.store}
	if _, err := r.ResolvePrincipal(e.ctx, id); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("outage: %v", err)
	}
}

type downPrincipals struct{ ports.PrincipalRepository }

func (downPrincipals) PrincipalByExternal(context.Context, domain.Provider, string) (domain.Principal, error) {
	return domain.Principal{}, errors.New("db down")
}

func TestAuditOnUnavailableAndEmptyAction(t *testing.T) {
	e := newEnv(t)
	op := e.user(t, domain.RoleOperator)
	p := *e.policy
	p.Memberships = failingMemberships{e.store}
	_ = p.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws, Action: domain.ActionPublish})
	_ = e.policy.Authorize(e.ctx, ports.AuthzRequest{UserID: op, WorkspaceID: e.ws})
	evs, _ := e.store.ListAudit(e.ctx, e.ws, ports.AuditFilter{})
	if len(evs) != 2 {
		t.Fatalf("want 2 events, got %+v", evs)
	}
	if evs[0].Action != auth.AuditInvalidRequest || evs[0].ReasonCode != auth.ReasonInvalidRequest {
		t.Errorf("empty action event: %+v", evs[0])
	}
	if evs[1].ReasonCode != auth.ReasonUnavailable || evs[1].Decision != domain.DecisionDeny {
		t.Errorf("unavailable event: %+v", evs[1])
	}
}

func TestResolveDisabledUserAuditsActor(t *testing.T) {
	e := newEnv(t)
	uid := ports.NewID[domain.UserID](e.ids)
	_ = e.store.CreateUser(e.ctx, domain.User{ID: uid, DisabledAt: t0})
	_ = e.store.CreatePrincipal(e.ctx, domain.Principal{ID: ports.NewID[domain.PrincipalID](e.ids), UserID: uid, Provider: domain.ProviderTailscale, ExternalSubject: "secret-subject"})
	_, _ = e.res.ResolvePrincipal(e.ctx, domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "secret-subject"})
	evs, _ := e.store.ListAudit(e.ctx, domain.WorkspaceID{}, ports.AuditFilter{})
	if len(evs) != 1 || evs[0].ActorUserID != uid || evs[0].ReasonCode != "user_inactive" {
		t.Fatalf("got %+v", evs)
	}
}
