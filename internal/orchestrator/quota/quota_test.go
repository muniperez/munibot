package quota_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/workers"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

type env struct {
	store *portstest.Store
	clock *portstest.Clock
	own   domain.Ownership
}

func newEnv() env {
	c := portstest.NewClock(t0)
	return env{
		store: portstest.NewStore(c), clock: c,
		own: domain.Ownership{
			WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.MustParse("00000000-0000-0000-0000-0000000000a1")),
			OwnerID:     domain.IDFromUUID[domain.UserID](uuid.MustParse("00000000-0000-0000-0000-0000000000b1")),
		},
	}
}

func (e env) tracker(t *testing.T, cfg quota.Config, avail quota.AvailabilityFunc) *quota.Tracker {
	t.Helper()
	tr, err := quota.New(e.store, e.clock, &portstest.IDs{}, cfg, avail, nil)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func (e env) sig(provider, acct string) quota.Signal {
	return quota.Signal{Ownership: e.own, Provider: provider, AccountRef: acct, ObservedAt: t0, Source: "provider"}
}

func TestKnownResetWaitsAndExpires(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	s := e.sig("claude-code", "a")
	s.ResetAt = t0.Add(time.Hour)
	d, err := tr.Observe(context.Background(), s)
	if err != nil || d.Action != quota.ActionWait || !d.EligibleAt.Equal(s.ResetAt) {
		t.Fatalf("got %+v, %v", d, err)
	}
	e.clock.Advance(2 * time.Hour)
	d, _ = tr.Decide(context.Background(), quota.Request{Ownership: e.own, Provider: "claude-code", AccountRef: "a"})
	if d.Action != quota.ActionProceed {
		t.Fatalf("after reset: %+v", d)
	}
}

func TestUnknownResetBlocksUntilCleared(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	d, _ := tr.Observe(context.Background(), e.sig("codex", "a"))
	if d.Action != quota.ActionBlock {
		t.Fatalf("got %+v", d)
	}
	e.clock.Advance(100 * time.Hour)
	req := quota.Request{Ownership: e.own, Provider: "codex", AccountRef: "a"}
	if d, _ = tr.Decide(context.Background(), req); d.Action != quota.ActionBlock {
		t.Fatalf("hold must persist without reset: %+v", d)
	}
	if err := tr.Clear(context.Background(), e.own.WorkspaceID, "codex", "a", ""); err != nil {
		t.Fatal(err)
	}
	if d, _ = tr.Decide(context.Background(), req); d.Action != quota.ActionProceed {
		t.Fatalf("after clear: %+v", d)
	}
}

func TestRateLimitWithoutHintCreatesNoHold(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	s := e.sig("codex", "a")
	s.RateLimited = true
	d, _ := tr.Observe(context.Background(), s)
	if d.Action != quota.ActionRetry {
		t.Fatalf("got %+v", d)
	}
	recs, _ := e.store.ListQuotaRecords(context.Background(), e.own.WorkspaceID)
	if len(recs) != 0 {
		t.Fatalf("invented hold: %+v", recs)
	}
	s.RetryAfter = time.Minute
	d, _ = tr.Observe(context.Background(), s)
	if d.Action != quota.ActionWait || !d.EligibleAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("with hint: %+v", d)
	}
}

func TestStaleSignalDoesNotOverwriteNewerHold(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	newer := e.sig("codex", "a")
	newer.ObservedAt = t0.Add(10 * time.Minute)
	newer.ResetAt = t0.Add(5 * time.Hour)
	if _, err := tr.Observe(ctx, newer); err != nil {
		t.Fatal(err)
	}
	stale := e.sig("codex", "a")
	stale.ResetAt = t0.Add(time.Hour)
	d, _ := tr.Observe(ctx, stale)
	if d.Action != quota.ActionWait || !d.EligibleAt.Equal(newer.ResetAt) {
		t.Fatalf("stale signal changed hold: %+v", d)
	}
	// Duplicate of the newer signal is also a no-op.
	if _, err := tr.Observe(ctx, newer); err != nil {
		t.Fatal(err)
	}
}

func TestPerAccountAndModelScope(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	s := e.sig("claude-code", "a")
	s.LimitModel = "opus"
	s.ResetAt = t0.Add(time.Hour)
	if _, err := tr.Observe(ctx, s); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		acct, model string
		want        quota.Action
	}{
		{"a", "opus", quota.ActionWait},
		{"a", "sonnet", quota.ActionProceed},
		{"b", "opus", quota.ActionProceed},
	}
	for _, c := range cases {
		d, _ := tr.Decide(ctx, quota.Request{Ownership: e.own, Provider: "claude-code", AccountRef: c.acct, Model: c.model})
		if d.Action != c.want {
			t.Errorf("%s/%s: got %s want %s", c.acct, c.model, d.Action, c.want)
		}
	}
}

func TestRerouteOnlyToConfiguredAvailableAlternative(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	cfg := quota.Config{Rules: []quota.Rule{{
		Provider: "claude-code", AccountRef: "a",
		Alternatives: []quota.Route{{Provider: "codex", AccountRef: "x"}, {Provider: "gemini", AccountRef: "y"}},
	}}}
	up := map[string]bool{"gemini": true}
	tr := e.tracker(t, cfg, func(_ context.Context, r quota.Route) bool { return up[r.Provider] })

	s := e.sig("claude-code", "a")
	s.ResetAt = t0.Add(time.Hour)
	d, _ := tr.Observe(ctx, s)
	if d.Action != quota.ActionReroute || d.Alternative.Provider != "gemini" {
		t.Fatalf("got %+v", d)
	}

	// Alternative itself exhausted: fall back to waiting, not to anything else.
	g := e.sig("gemini", "y")
	g.ResetAt = t0.Add(30 * time.Minute)
	if _, err := tr.Observe(ctx, g); err != nil {
		t.Fatal(err)
	}
	d, _ = tr.Decide(ctx, quota.Request{Ownership: e.own, Provider: "claude-code", AccountRef: "a"})
	if d.Action != quota.ActionWait {
		t.Fatalf("got %+v", d)
	}

	// Unconfigured provider never reroutes even if others are available.
	c := e.sig("copilot", "z")
	c.ResetAt = t0.Add(time.Hour)
	if d, _ = tr.Observe(ctx, c); d.Action != quota.ActionWait {
		t.Fatalf("got %+v", d)
	}
}

func TestNilAvailabilityNeverReroutes(t *testing.T) {
	e := newEnv()
	cfg := quota.Config{Rules: []quota.Rule{{Provider: "codex", Alternatives: []quota.Route{{Provider: "gemini"}}}}}
	tr := e.tracker(t, cfg, nil)
	if d, _ := tr.Observe(context.Background(), e.sig("codex", "a")); d.Action != quota.ActionBlock {
		t.Fatalf("got %+v", d)
	}
}

func TestOpenCodeAlternativeRejected(t *testing.T) {
	e := newEnv()
	for _, cfg := range []quota.Config{
		{Rules: []quota.Rule{{Provider: "codex", Alternatives: []quota.Route{{Provider: "opencode"}}}}},
		{Rules: []quota.Rule{{Provider: "opencode", Alternatives: []quota.Route{{Provider: "codex"}}}}},
	} {
		if _, err := quota.New(e.store, e.clock, &portstest.IDs{}, cfg, nil, nil); err == nil {
			t.Errorf("config %+v accepted", cfg)
		}
	}
}

func TestSignalExtraction(t *testing.T) {
	e := newEnv()
	reset := t0.Add(time.Hour)
	ev := workers.Event{Kind: workers.EventQuota, Timestamp: t0, Limit: &workers.Limit{ResetAt: &reset, Source: workers.SourceProvider}}
	s, ok := quota.SignalFromEvent(ev, e.own, "codex", "a", domain.JobID{})
	if !ok || !s.ResetAt.Equal(reset) || s.RateLimited || s.Source != "provider" {
		t.Fatalf("got %+v %v", s, ok)
	}
	if _, ok := quota.SignalFromEvent(workers.Event{Kind: workers.EventProgress}, e.own, "codex", "a", domain.JobID{}); ok {
		t.Fatal("progress is not a limit signal")
	}
	werr := &workers.Error{Kind: workers.ErrQuotaExhausted, Provider: workers.ProviderCodex}
	s, ok = quota.SignalFromError(werr, e.own, "a", domain.JobID{}, t0)
	if !ok || s.Provider != "codex" || !s.ResetAt.IsZero() {
		t.Fatalf("got %+v %v", s, ok)
	}
	if _, ok := quota.SignalFromError(&workers.Error{Kind: workers.ErrSessionFailed}, e.own, "a", domain.JobID{}, t0); ok {
		t.Fatal("generic failure is not quota")
	}
}

func TestRecordUsagePreservesUnknown(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	run := domain.IDFromUUID[domain.RunID](uuid.MustParse("00000000-0000-0000-0000-0000000000c1"))
	in := int64(0)
	r := quota.Route{Provider: "codex", AccountRef: "a"}
	if err := tr.RecordUsage(ctx, e.own, run, 1, r, workers.Usage{Input: &in, Unit: "tokens", Source: workers.SourceProvider}, t0); err != nil {
		t.Fatal(err)
	}
	if err := tr.RecordUsage(ctx, e.own, run, 2, r, workers.Usage{Source: workers.SourceEstimate}, t0); err != nil {
		t.Fatal(err)
	}
	got := e.store.Usage()
	byseq := map[int64]domain.UsageObservation{}
	for _, u := range got {
		byseq[u.Seq] = u
	}
	if u := byseq[1]; !u.Known || u.Value != 0 || u.Provenance != "provider" {
		t.Errorf("reported zero lost: %+v", u)
	}
	if u := byseq[2]; u.Known || u.Provenance != "adapter" {
		t.Errorf("absent usage must be unknown: %+v", u)
	}
}

var _ ports.QuotaRepository = (*portstest.Store)(nil)

func TestRateLimitUnderActiveHoldDoesNotRetry(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	q := e.sig("codex", "a")
	q.ResetAt = t0.Add(time.Hour)
	if _, err := tr.Observe(ctx, q); err != nil {
		t.Fatal(err)
	}
	rl := e.sig("codex", "a")
	rl.RateLimited = true
	rl.ObservedAt = t0.Add(time.Minute)
	d, _ := tr.Observe(ctx, rl)
	if d.Action != quota.ActionWait || !d.EligibleAt.Equal(q.ResetAt) {
		t.Fatalf("got %+v", d)
	}
}

func TestSameAttemptKeepsExplicitReset(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	run := domain.IDFromUUID[domain.RunID](uuid.MustParse("00000000-0000-0000-0000-0000000000c1"))
	ev := e.sig("codex", "a")
	ev.Attempt, ev.ResetAt = run, t0.Add(time.Hour)
	if _, err := tr.Observe(ctx, ev); err != nil {
		t.Fatal(err)
	}
	term := e.sig("codex", "a") // terminal error: no hint
	term.Attempt, term.ObservedAt = run, t0.Add(time.Second)
	d, _ := tr.Observe(ctx, term)
	if d.Action != quota.ActionWait || !d.EligibleAt.Equal(ev.ResetAt) {
		t.Fatalf("reset erased: %+v", d)
	}

	// Error first, explicit reset arriving later with an equal timestamp.
	e2 := newEnv()
	tr2 := e2.tracker(t, quota.Config{}, nil)
	first := e2.sig("codex", "a")
	first.Attempt = run
	if d, _ = tr2.Observe(ctx, first); d.Action != quota.ActionBlock {
		t.Fatalf("got %+v", d)
	}
	late := e2.sig("codex", "a")
	late.Attempt, late.ResetAt = run, t0.Add(time.Hour)
	if d, _ = tr2.Observe(ctx, late); d.Action != quota.ActionWait {
		t.Fatalf("got %+v", d)
	}
}

// racingStore applies a newer competing write before the first update lands.
type racingStore struct {
	ports.QuotaRepository
	rival domain.QuotaRecord
	done  bool
}

func (r *racingStore) PutQuotaRecord(ctx context.Context, q domain.QuotaRecord, v int64) error {
	if !r.done {
		r.done = true
		if err := r.QuotaRepository.PutQuotaRecord(ctx, r.rival, v); err != nil {
			return err
		}
	}
	return r.QuotaRepository.PutQuotaRecord(ctx, q, v)
}

func TestConcurrentObservationKeepsNewerHold(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	newer := domain.QuotaRecord{
		ID: domain.IDFromUUID[domain.QuotaRecordID](uuid.MustParse("00000000-0000-0000-0000-0000000000d1")), Ownership: e.own,
		Provider: "codex", AccountRef: "a", Scope: quota.ProviderScope, Version: 1,
		ResetAt: t0.Add(5 * time.Hour), LastObservedAt: t0.Add(time.Hour), Source: "provider",
	}
	rs := &racingStore{QuotaRepository: e.store, rival: newer}
	tr, err := quota.New(rs, e.clock, &portstest.IDs{}, quota.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := e.sig("codex", "a")
	old.ResetAt = t0.Add(time.Hour)
	d, err := tr.Observe(ctx, old)
	if err != nil || d.Action != quota.ActionWait || !d.EligibleAt.Equal(newer.ResetAt) {
		t.Fatalf("newer hold dropped: %+v, %v", d, err)
	}
}

func TestSelectedModelDoesNotScopeHold(t *testing.T) {
	e := newEnv()
	tr := e.tracker(t, quota.Config{}, nil)
	ctx := context.Background()
	s := e.sig("claude-code", "a")
	s.ResetAt = t0.Add(time.Hour)
	if _, err := tr.Observe(ctx, s); err != nil {
		t.Fatal(err)
	}
	d, _ := tr.Decide(ctx, quota.Request{Ownership: e.own, Provider: "claude-code", AccountRef: "a", Model: "sonnet"})
	if d.Action != quota.ActionWait {
		t.Fatalf("provider-scoped hold must cover any model: %+v", d)
	}
}

func TestRerouteMatchesRoleAccountAndSkipsTried(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	cfg := quota.Config{Rules: []quota.Rule{{
		Role: "reviewer", Provider: "claude-code", AccountRef: "a",
		Alternatives: []quota.Route{{Provider: "codex", AccountRef: "x"}, {Provider: "gemini", AccountRef: "y"}},
	}}}
	tr := e.tracker(t, cfg, func(context.Context, quota.Route) bool { return true })
	mk := func(role, acct string, tried ...quota.Route) quota.Signal {
		s := e.sig("claude-code", acct)
		s.ResetAt, s.Role, s.Tried = t0.Add(time.Hour), role, tried
		return s
	}
	if d, _ := tr.Observe(ctx, mk("implementer", "a")); d.Action != quota.ActionWait {
		t.Fatalf("wrong role rerouted: %+v", d)
	}
	if d, _ := tr.Observe(ctx, mk("reviewer", "b")); d.Action != quota.ActionWait {
		t.Fatalf("wrong account rerouted: %+v", d)
	}
	if d, _ := tr.Observe(ctx, mk("reviewer", "a")); d.Action != quota.ActionReroute || d.Alternative.Provider != "codex" {
		t.Fatalf("got %+v", d)
	}
	d, _ := tr.Observe(ctx, mk("reviewer", "a", quota.Route{Provider: "codex", AccountRef: "x"}))
	if d.Action != quota.ActionReroute || d.Alternative.Provider != "gemini" {
		t.Fatalf("tried route re-picked: %+v", d)
	}
}
