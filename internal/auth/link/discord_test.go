package link

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

var _ discord.LinkRedeemer = (*Service)(nil)

type fixture struct {
	svc   *Service
	store *portstest.Store
	clock *portstest.Clock
	ids   *portstest.IDs
	ws    domain.WorkspaceID
	a, b  domain.Actor
}

func newFixture(t *testing.T, mut func(*Config)) *fixture {
	t.Helper()
	clock := portstest.NewClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	f := &fixture{store: portstest.NewStore(clock), clock: clock, ids: &portstest.IDs{}}
	f.ws = ports.NewID[domain.WorkspaceID](f.ids)
	ctx := context.Background()
	for _, a := range []*domain.Actor{&f.a, &f.b} {
		a.UserID, a.WorkspaceID = ports.NewID[domain.UserID](f.ids), f.ws
		if err := f.store.CreateUser(ctx, domain.User{ID: a.UserID, CreatedAt: clock.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Store: f.store, Clock: clock, IDs: f.ids, Logger: slog.New(slog.DiscardHandler)}
	if mut != nil {
		mut(&cfg)
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	f.svc = svc
	return f
}

func discordID(sub string) domain.ExternalIdentity {
	return domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: sub, LoginName: "name-" + sub}
}

func (f *fixture) issue(t *testing.T, a domain.Actor) string {
	t.Helper()
	c, err := f.svc.IssueDiscordCode(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	return c.Code
}

func (f *fixture) owner(t *testing.T, p domain.Provider, sub string) domain.UserID {
	t.Helper()
	pr, err := f.store.PrincipalByExternal(context.Background(), p, sub)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.UserID{}
	}
	if err != nil {
		t.Fatal(err)
	}
	return pr.UserID
}

func (f *fixture) audits(t *testing.T, decision domain.Decision) []domain.AuditEvent {
	t.Helper()
	var out []domain.AuditEvent
	for _, ws := range []domain.WorkspaceID{f.ws, {}} {
		evs, err := f.store.ListAudit(context.Background(), ws, ports.AuditFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			if e.Decision == decision && e.Action == AuditLink {
				out = append(out, e)
			}
		}
	}
	return out
}

func TestDiscordCodeLinksOnceAndIsHashed(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	code := f.issue(t, f.a)
	if len(code) != 14 || code[4] != '-' || code[9] != '-' {
		t.Fatalf("code format %q", code)
	}
	// Lower case and confusables are accepted.
	typed := strings.ToLower(strings.ReplaceAll(code, "-", " "))
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), typed); err != nil {
		t.Fatal(err)
	}
	if got := f.owner(t, domain.ProviderDiscord, "d1"); got != f.a.UserID {
		t.Fatalf("d1 owner = %v", got)
	}
	if ev := f.audits(t, domain.DecisionAllow); len(ev) != 1 || ev[0].ActorUserID != f.a.UserID || ev[0].WorkspaceID != f.ws {
		t.Fatalf("allow audits = %+v", ev)
	}
	if err := f.svc.RedeemLinkCode(ctx, discordID("d2"), code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("reuse: %v", err)
	}
	if f.owner(t, domain.ProviderDiscord, "d2") != (domain.UserID{}) {
		t.Fatal("reused code linked d2")
	}
	// The plaintext code is never stored: it must not consume by any other hash.
	if _, err := f.store.ConsumeCode(ctx, domain.CodeDiscordLink, domain.HashCode(code)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("dashed code stored: %v", err)
	}
}

func TestDiscordCodeExpiresAndIsSuperseded(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	old := f.issue(t, f.a)
	cur := f.issue(t, f.a)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), old); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("superseded code: %v", err)
	}
	f.clock.Advance(DefaultCodeTTL)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), cur); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("expired code: %v", err)
	}
	if f.owner(t, domain.ProviderDiscord, "d1") != (domain.UserID{}) {
		t.Fatal("expired code linked")
	}
}

func TestDiscordRebindingRefused(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), f.issue(t, f.b)); err != nil {
		t.Fatal(err)
	}
	// d1 belongs to B; A's code must not move it, and A's code stays usable.
	code := f.issue(t, f.a)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), code); !errors.Is(err, ErrAlreadyBound) {
		t.Fatalf("rebind: %v", err)
	}
	if got := f.owner(t, domain.ProviderDiscord, "d1"); got != f.b.UserID {
		t.Fatalf("d1 moved to %v", got)
	}
	if ev := f.audits(t, domain.DecisionDeny); len(ev) != 1 || ev[0].ReasonCode != "identity_unavailable" || ev[0].ActorUserID != f.a.UserID {
		t.Fatalf("deny audits = %+v", ev)
	}
	if err := f.svc.RedeemLinkCode(ctx, discordID("d2"), code); err != nil {
		t.Fatalf("code after refused rebind: %v", err)
	}
	// Relinking an identity the user already holds is a harmless no-op.
	if err := f.svc.RedeemLinkCode(ctx, discordID("d2"), f.issue(t, f.a)); err != nil {
		t.Fatalf("relink own identity: %v", err)
	}
}

func TestDiscordRedeemRejectsWrongInputs(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	code := f.issue(t, f.a)
	gh := domain.ExternalIdentity{Provider: domain.ProviderGitHub, Subject: "1"}
	if err := f.svc.RedeemLinkCode(ctx, gh, code); !errors.Is(err, ErrNotLinkable) {
		t.Fatalf("non-discord identity: %v", err)
	}
	if err := f.svc.RedeemLinkCode(ctx, domain.ExternalIdentity{Provider: domain.ProviderDiscord}, code); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("missing subject: %v", err)
	}
	for _, bad := range []string{"", "short", code + "X", "!!!!-!!!!-!!!!"} {
		if err := f.svc.RedeemLinkCode(ctx, discordID("d9"), bad); !errors.Is(err, ErrInvalidCode) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// A code of another purpose with the same secret never links.
	enroll := domain.OneTimeCode{ID: ports.NewID[domain.OneTimeCodeID](f.ids), Purpose: domain.CodeOwnerEnrollment,
		Hash: domain.HashCode("ABCDEFGHJKMN"), ExpiresAt: f.clock.Now().Add(time.Hour)}
	if err := f.store.CreateCode(ctx, enroll); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), "ABCD-EFGH-JKMN"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("wrong purpose: %v", err)
	}
}

func TestDiscordDisabledUserCodeRefused(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	off := domain.Actor{UserID: ports.NewID[domain.UserID](f.ids), WorkspaceID: f.ws}
	if err := f.store.CreateUser(ctx, domain.User{ID: off.UserID, DisabledAt: f.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	code := f.issue(t, off)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), code); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("disabled user: %v", err)
	}
}

func TestDiscordRateLimits(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	for range perKeyAttempts {
		if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), "0000-0000-0000"); !errors.Is(err, ErrInvalidCode) {
			t.Fatal(err)
		}
	}
	code := f.issue(t, f.a)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), code); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over limit: %v", err)
	}
	// Other identities are unaffected; the limited one recovers over time.
	f.clock.Advance(limiterWindow / perKeyAttempts)
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), code); err != nil {
		t.Fatalf("after window: %v", err)
	}

	for range perKeyAttempts {
		f.issue(t, f.b)
	}
	if _, err := f.svc.IssueDiscordCode(ctx, f.b); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("issue limit: %v", err)
	}
}

func TestUnlink(t *testing.T) {
	disabled := map[domain.PrincipalID]time.Time{}
	var store *portstest.Store
	f := newFixture(t, func(c *Config) {
		store = c.Store.(*portstest.Store)
		c.Disabler = disabler{store: store, disabled: disabled}
	})
	ctx := context.Background()
	if err := f.svc.RedeemLinkCode(ctx, discordID("d1"), f.issue(t, f.a)); err != nil {
		t.Fatal(err)
	}
	ts := domain.Principal{ID: ports.NewID[domain.PrincipalID](f.ids), UserID: f.a.UserID, Provider: domain.ProviderTailscale, ExternalSubject: "ts1"}
	if err := store.CreatePrincipal(ctx, ts); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Unlink(ctx, f.a, ts.ID); !errors.Is(err, ErrNotLinkable) {
		t.Fatalf("tailscale unlink: %v", err)
	}
	d1, _ := store.PrincipalByExternal(ctx, domain.ProviderDiscord, "d1")
	if err := f.svc.Unlink(ctx, f.b, d1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other user's principal: %v", err)
	}
	if err := f.svc.Unlink(ctx, f.a, d1.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := disabled[d1.ID]; !ok || len(disabled) != 1 {
		t.Fatalf("disabled = %v", disabled)
	}
}

type disabler struct {
	store    *portstest.Store
	disabled map[domain.PrincipalID]time.Time
}

func (d disabler) DisablePrincipal(_ context.Context, id domain.PrincipalID, at time.Time) error {
	d.disabled[id] = at
	return nil
}

func TestDiscordConcurrentIssuanceLeavesOneCode(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	codes := make([]string, perKeyAttempts)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = f.issue(t, f.a) })
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if f.svc.RedeemLinkCode(ctx, discordID("c"+strconv.Itoa(i)), c) == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d usable codes after concurrent issuance", ok)
	}
}

func TestDiscordIssuanceTakesOwnerLock(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	key := domain.LeaseKey{WorkspaceID: f.ws, Kind: issueLockKind, ID: f.a.UserID.String()}
	l, err := f.store.AcquireLease(ctx, key, f.a.UserID, "other", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.IssueDiscordCode(ctx, f.a); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("issue while locked: %v", err)
	}
	if err := f.store.ReleaseLease(ctx, key, l.Token); err != nil {
		t.Fatal(err)
	}
	f.issue(t, f.a)
}

func TestDiscordPerCodeLimit(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	for i := range perKeyAttempts {
		if err := f.svc.RedeemLinkCode(ctx, discordID("x"+strconv.Itoa(i)), "1111-2222-3333"); !errors.Is(err, ErrInvalidCode) {
			t.Fatal(err)
		}
	}
	if err := f.svc.RedeemLinkCode(ctx, discordID("fresh"), "1111-2222-3333"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("per-code limit: %v", err)
	}
}
