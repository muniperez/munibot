package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

type identityEnv struct {
	db         *postgres.DB
	users      *postgres.UserStore
	principals *postgres.PrincipalStore
	workspaces *postgres.WorkspaceStore
	members    *postgres.MembershipStore
	audit      *postgres.AuditStore
	codes      *postgres.CodeStore
}

func newIdentityEnv(t *testing.T) identityEnv {
	db := postgres.New(pgtest.New(t))
	return identityEnv{db, postgres.NewUserStore(db), postgres.NewPrincipalStore(db), postgres.NewWorkspaceStore(db),
		postgres.NewMembershipStore(db), postgres.NewAuditStore(db), postgres.NewCodeStore(db)}
}

func newUser(t *testing.T, e identityEnv) domain.UserID {
	t.Helper()
	id := domain.IDFromUUID[domain.UserID](uuid.New())
	if err := e.users.CreateUser(context.Background(), domain.User{ID: id}); err != nil {
		t.Fatal(err)
	}
	return id
}

func newWorkspace(t *testing.T, e identityEnv, owner domain.UserID) domain.WorkspaceID {
	t.Helper()
	ctx := context.Background()
	id := domain.IDFromUUID[domain.WorkspaceID](uuid.New())
	if err := e.workspaces.CreateWorkspace(ctx, domain.Workspace{ID: id, Name: "w", CreatedByUserID: owner}); err != nil {
		t.Fatal(err)
	}
	if err := e.members.PutMembership(ctx, domain.Membership{WorkspaceID: id, UserID: owner, Role: domain.RoleOwner}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestIdentityPrincipals(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	u1, u2 := newUser(t, e), newUser(t, e)
	p := domain.Principal{ID: domain.IDFromUUID[domain.PrincipalID](uuid.New()), UserID: u1,
		Provider: domain.ProviderDiscord, ExternalSubject: "AbC123", DisplayName: "old"}
	if err := e.principals.CreatePrincipal(ctx, p); err != nil {
		t.Fatal(err)
	}

	got, err := e.principals.PrincipalByExternal(ctx, domain.ProviderDiscord, "AbC123")
	if err != nil || got.ID != p.ID || got.UserID != u1 || !got.Active() {
		t.Fatalf("got %+v err %v", got, err)
	}
	// Subjects are case-sensitive and scoped by provider.
	for _, c := range []struct {
		prov domain.Provider
		sub  string
	}{{domain.ProviderDiscord, "abc123"}, {domain.ProviderGitHub, "AbC123"}} {
		if _, err := e.principals.PrincipalByExternal(ctx, c.prov, c.sub); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("%v: want not found, got %v", c, err)
		}
	}

	// A subject cannot be claimed by another user, even when disabled.
	if _, err := e.db.Pool().Exec(ctx, `UPDATE principals SET disabled_at = now() WHERE id = $1`, p.ID); err != nil {
		t.Fatal(err)
	}
	dup := domain.Principal{ID: domain.IDFromUUID[domain.PrincipalID](uuid.New()), UserID: u2,
		Provider: domain.ProviderDiscord, ExternalSubject: "AbC123"}
	if err := e.principals.CreatePrincipal(ctx, dup); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	got, _ = e.principals.PrincipalByExternal(ctx, domain.ProviderDiscord, "AbC123")
	if got.Active() {
		t.Fatal("principal should be disabled")
	}

	at := time.Now().UTC().Truncate(time.Millisecond)
	if err := e.principals.UpdatePrincipalProfile(ctx, p.ID, "new", "login", at); err != nil {
		t.Fatal(err)
	}
	list, err := e.principals.ListPrincipals(ctx, u1)
	if err != nil || len(list) != 1 || list[0].DisplayName != "new" || list[0].LoginName != "login" || !list[0].ProfileUpdatedAt.Equal(at) {
		t.Fatalf("list %+v err %v", list, err)
	}
	missing := domain.IDFromUUID[domain.PrincipalID](uuid.New())
	if err := e.principals.UpdatePrincipalProfile(ctx, missing, "x", "y", at); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestIdentityMembershipsKeepOwner(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	owner, other := newUser(t, e), newUser(t, e)
	ws := newWorkspace(t, e, owner)

	put := func(u domain.UserID, r domain.Role, revoked bool) error {
		m := domain.Membership{WorkspaceID: ws, UserID: u, Role: r, CreatedByUserID: owner}
		if revoked {
			m.RevokedAt = time.Now()
		}
		return e.members.PutMembership(ctx, m)
	}
	if err := put(other, domain.RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	if err := put(other, domain.RoleOperator, false); err != nil {
		t.Fatal(err)
	}
	if got, err := e.members.GetMembership(ctx, ws, other); err != nil || got.Role != domain.RoleOperator || !got.Active() {
		t.Fatalf("got %+v err %v", got, err)
	}

	// The sole owner can be neither demoted nor revoked.
	for _, err := range []error{put(owner, domain.RoleViewer, false), put(owner, domain.RoleOwner, true)} {
		if !errors.Is(err, domain.ErrFailedPrecondition) || domain.CodeOf(err) != "last_owner" {
			t.Fatalf("want last_owner, got %v", err)
		}
	}
	if got, _ := e.members.GetMembership(ctx, ws, owner); got.Role != domain.RoleOwner || !got.Active() {
		t.Fatalf("owner changed: %+v", got)
	}

	// With a second owner, the first can step down.
	if err := put(other, domain.RoleOwner, false); err != nil {
		t.Fatal(err)
	}
	if err := put(owner, domain.RoleOwner, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.members.GetMembership(ctx, ws, owner); got.Active() {
		t.Fatal("revoked membership must not be active")
	}
	if err := put(other, domain.RoleOperator, false); !errors.Is(err, domain.ErrFailedPrecondition) {
		t.Fatalf("want last_owner, got %v", err)
	}

	all, err := e.members.ListMemberships(ctx, ws)
	if err != nil || len(all) != 2 {
		t.Fatalf("list %+v err %v", all, err)
	}
	mine, err := e.members.ListUserMemberships(ctx, other)
	if err != nil || len(mine) != 1 {
		t.Fatalf("user list %+v err %v", mine, err)
	}
	if err := put(other, domain.Role("admin"), false); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("want invalid, got %v", err)
	}
	if _, err := e.members.GetMembership(ctx, ws, domain.IDFromUUID[domain.UserID](uuid.New())); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestIdentityAuditAppendOnly(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	owner := newUser(t, e)
	ws := newWorkspace(t, e, owner)
	base := time.Now().Add(-time.Hour).UTC()
	for i, a := range []string{"identity.link", "job.submit", "job.cancel"} {
		err := e.audit.AppendAudit(ctx, domain.AuditEvent{WorkspaceID: ws, ActorUserID: owner, Action: a,
			Decision: domain.DecisionAllow, Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "k"},
			OccurredAt: base.Add(time.Duration(i) * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Unauthenticated denial: no actor, no workspace.
	if err := e.audit.AppendAudit(ctx, domain.AuditEvent{Action: "job.submit", Decision: domain.DecisionDeny, ReasonCode: "unbound"}); err != nil {
		t.Fatal(err)
	}

	got, err := e.audit.ListAudit(ctx, ws, ports.AuditFilter{})
	if err != nil || len(got) != 3 || got[0].Action != "job.cancel" || got[2].Action != "identity.link" {
		t.Fatalf("got %+v err %v", got, err)
	}
	if got[0].Source.Source != domain.SourceDiscord || got[0].ActorUserID != owner {
		t.Fatalf("fields lost: %+v", got[0])
	}
	got, _ = e.audit.ListAudit(ctx, ws, ports.AuditFilter{Since: base.Add(time.Minute), Limit: 1})
	if len(got) != 1 || got[0].Action != "job.cancel" {
		t.Fatalf("filtered %+v", got)
	}

	for _, q := range []string{`UPDATE audit_events SET action = 'x'`, `DELETE FROM audit_events`, `TRUNCATE audit_events`} {
		if _, err := e.db.Pool().Exec(ctx, q); err == nil {
			t.Fatalf("%s should be rejected", q)
		}
	}
}

func TestIdentityCodes(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	owner := newUser(t, e)
	ws := newWorkspace(t, e, owner)
	newCode := func(secret string, purpose domain.CodePurpose, ttl time.Duration) domain.OneTimeCode {
		c := domain.OneTimeCode{ID: domain.IDFromUUID[domain.OneTimeCodeID](uuid.New()), Purpose: purpose,
			Hash: domain.HashCode(secret), WorkspaceID: ws, OwnerID: owner, ExpiresAt: time.Now().Add(ttl)}
		if err := e.codes.CreateCode(ctx, c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	c := newCode("one", domain.CodeDiscordLink, time.Hour)
	if err := e.codes.CreateCode(ctx, c); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate hash: want conflict, got %v", err)
	}
	if _, err := e.codes.ConsumeCode(ctx, domain.CodeOwnerEnrollment, c.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("wrong purpose: %v", err)
	}
	got, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, c.Hash)
	if err != nil || got.ID != c.ID || got.OwnerID != owner || got.ConsumedAt.IsZero() || got.Hash != c.Hash {
		t.Fatalf("got %+v err %v", got, err)
	}
	if _, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, c.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("replay: %v", err)
	}

	expired := newCode("old", domain.CodeDiscordLink, -time.Minute)
	if _, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, expired.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expired: %v", err)
	}

	// Rolled-back consumption leaves the code usable.
	tx := newCode("tx", domain.CodeDiscordLink, time.Hour)
	_ = e.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, tx.Hash); err != nil {
			t.Fatal(err)
		}
		return errors.New("rollback")
	})
	if _, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, tx.Hash); err != nil {
		t.Fatalf("after rollback: %v", err)
	}

	a, b := newCode("a", domain.CodeDiscordLink, time.Hour), newCode("b", domain.CodeDiscordLink, time.Hour)
	if n, err := e.codes.RevokeCodes(ctx, domain.CodeDiscordLink, owner); err != nil || n != 2 {
		t.Fatalf("revoked %d err %v", n, err)
	}
	for _, c := range []domain.OneTimeCode{a, b} {
		if _, err := e.codes.ConsumeCode(ctx, domain.CodeDiscordLink, c.Hash); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("revoked code consumed: %v", err)
		}
	}

	// Owner enrollment codes exist before any workspace or user.
	enroll := domain.OneTimeCode{ID: domain.IDFromUUID[domain.OneTimeCodeID](uuid.New()), Purpose: domain.CodeOwnerEnrollment,
		Hash: domain.HashCode("enroll"), ExpiresAt: time.Now().Add(time.Hour)}
	if err := e.codes.CreateCode(ctx, enroll); err != nil {
		t.Fatal(err)
	}
	if got, err := e.codes.ConsumeCode(ctx, domain.CodeOwnerEnrollment, enroll.Hash); err != nil || !got.WorkspaceID.IsZero() || !got.OwnerID.IsZero() {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestIdentityRejectedMembershipChangeNotLeftPending(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	owner := newUser(t, e)
	ws := newWorkspace(t, e, owner)
	err := e.db.WithTx(ctx, func(ctx context.Context) error {
		err := e.members.PutMembership(ctx, domain.Membership{WorkspaceID: ws, UserID: owner, Role: domain.RoleViewer})
		if domain.CodeOf(err) != "last_owner" {
			t.Fatalf("want last_owner, got %v", err)
		}
		return nil // the outer transaction commits anyway
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := e.members.GetMembership(ctx, ws, owner); got.Role != domain.RoleOwner {
		t.Fatalf("rejected demotion was committed: %+v", got)
	}
}

func TestIdentityConcurrentOwnerDemotions(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	a, b := newUser(t, e), newUser(t, e)
	ws := newWorkspace(t, e, a)
	if err := e.members.PutMembership(ctx, domain.Membership{WorkspaceID: ws, UserID: b, Role: domain.RoleOwner}); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for _, u := range []domain.UserID{a, b} {
		go func() {
			errs <- e.members.PutMembership(ctx, domain.Membership{WorkspaceID: ws, UserID: u, Role: domain.RoleViewer})
		}()
	}
	var failed int
	for range 2 {
		if err := <-errs; err != nil {
			if domain.CodeOf(err) != "last_owner" {
				t.Fatalf("unexpected error %v", err)
			}
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("exactly one demotion must fail, got %d", failed)
	}
}

func TestIdentityOwnerlessCodesAndWorkspacelessAudit(t *testing.T) {
	ctx := context.Background()
	e := newIdentityEnv(t)
	c := domain.OneTimeCode{ID: domain.IDFromUUID[domain.OneTimeCodeID](uuid.New()), Purpose: domain.CodeOwnerEnrollment,
		Hash: domain.HashCode("enroll"), ExpiresAt: time.Now().Add(time.Hour)}
	if err := e.codes.CreateCode(ctx, c); err != nil {
		t.Fatal(err)
	}
	if n, err := e.codes.RevokeCodes(ctx, domain.CodeOwnerEnrollment, domain.UserID{}); err != nil || n != 1 {
		t.Fatalf("revoked %d err %v", n, err)
	}
	if _, err := e.codes.ConsumeCode(ctx, domain.CodeOwnerEnrollment, c.Hash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("revoked code consumed: %v", err)
	}

	if err := e.audit.AppendAudit(ctx, domain.AuditEvent{Action: "job.submit", Decision: domain.DecisionDeny, ReasonCode: "unbound"}); err != nil {
		t.Fatal(err)
	}
	got, err := e.audit.ListAudit(ctx, domain.WorkspaceID{}, ports.AuditFilter{})
	if err != nil || len(got) != 1 || got[0].ReasonCode != "unbound" || !got[0].WorkspaceID.IsZero() {
		t.Fatalf("got %+v err %v", got, err)
	}
}
