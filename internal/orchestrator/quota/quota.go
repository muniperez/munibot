// Package quota tracks provider usage and limit signals per provider/account
// and decides whether affected work waits, blocks, retries, or reroutes. See
// docs/specs/orchestration.md (Quota and retry) and docs/specs/workers.md
// (Usage, quotas, and observability).
//
// Limits are detected only from typed Quota/RateLimited events or
// QuotaExhausted/RateLimited adapter errors; reset times are never inferred
// from prose or runtime. Rerouting happens only to an alternative that the
// operator configured explicitly and that is currently available. OpenCode and
// direct API routes are never rescue paths and are rejected from the config.
package quota

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// ProviderScope is the hold scope used when the provider reports no model.
const ProviderScope = "provider"

// Route identifies a native CLI provider, a non-secret credential account
// reference, and optionally a model.
type Route struct {
	Provider   string
	AccountRef string
	Model      string
}

// Rule lists the explicitly configured alternatives for one exhausted
// source. Role and AccountRef match the source exactly; an empty value matches
// any (set them to avoid rerouting the wrong role or account).
type Rule struct {
	Role         string
	Provider     string
	AccountRef   string
	Alternatives []Route
}

func (r Rule) matches(role string, from Route) bool {
	return r.Provider == from.Provider &&
		(r.Role == "" || r.Role == role) &&
		(r.AccountRef == "" || r.AccountRef == from.AccountRef)
}

// Config is the explicit operator quota policy.
type Config struct {
	// Rules are checked in order; each matching rule contributes its ordered
	// alternatives. Sources without a matching rule never reroute.
	Rules []Rule
}

// Validate rejects routes that would silently substitute OpenCode.
func (c Config) Validate() error {
	for _, r := range c.Rules {
		if r.Provider == "" {
			return fmt.Errorf("quota: rule has no provider")
		}
		if r.Provider == string(workers.ProviderOpenCode) {
			return fmt.Errorf("quota: opencode cannot have quota alternatives configured")
		}
		for _, a := range r.Alternatives {
			if a.Provider == "" {
				return fmt.Errorf("quota: alternative for %q has no provider", r.Provider)
			}
			if a.Provider == string(workers.ProviderOpenCode) {
				return fmt.Errorf("quota: alternative for %q: opencode is never a quota fallback", r.Provider)
			}
		}
	}
	return nil
}

// AvailabilityFunc reports whether a configured alternative's native CLI and
// account are installed, authenticated, and verified right now.
type AvailabilityFunc func(ctx context.Context, r Route) bool

// maxCASAttempts bounds reload-and-retry on concurrent hold updates.
const maxCASAttempts = 5

// maxAttemptMemory bounds the per-attempt reset memory.
const maxAttemptMemory = 4096

type attemptKey struct {
	ws                      domain.WorkspaceID
	provider, account, scop string
	run                     domain.RunID
}

// Tracker records usage and limit holds and makes wait/reroute decisions.
type Tracker struct {
	store     ports.QuotaRepository
	clock     ports.Clock
	ids       ports.IDGenerator
	cfg       Config
	available AvailabilityFunc
	log       *slog.Logger

	mu       sync.Mutex
	attempts map[attemptKey]time.Time // zero value: seen with no explicit reset
}

// New builds a Tracker. available may be nil, in which case no alternative is
// ever considered available (fail closed). log may be nil.
func New(store ports.QuotaRepository, clock ports.Clock, ids ports.IDGenerator, cfg Config, available AvailabilityFunc, log *slog.Logger) (*Tracker, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &Tracker{store: store, clock: clock, ids: ids, cfg: cfg, available: available, log: log,
		attempts: map[attemptKey]time.Time{}}, nil
}

// Signal is a normalized limit observation.
type Signal struct {
	Ownership  domain.Ownership
	Provider   string
	AccountRef string
	// LimitModel scopes the hold to a model only when the provider explicitly
	// reported a model-scoped limit. Leave empty otherwise: the selected model
	// is not evidence of the limit's scope, so the hold covers the
	// provider/account.
	LimitModel string
	// Role is the worker role (e.g. planner, implementer) that hit the limit;
	// it selects reroute rules.
	Role string
	Job  domain.JobID
	// Attempt correlates signals of one run so a later terminal error without a
	// hint cannot erase a reset the same attempt already reported.
	Attempt domain.RunID
	// Tried lists routes already used in this incident; they are never chosen
	// as a reroute alternative again.
	Tried []Route
	// RateLimited marks a temporary rate limit. Without a reset or retry hint
	// it creates no hold (same-route bounded retry applies) unless a hold is
	// already active.
	RateLimited bool
	ObservedAt  time.Time
	ResetAt     time.Time
	RetryAfter  time.Duration
	Source      string
}

// SignalFromEvent converts a Quota/RateLimited worker event. ok is false for
// other event kinds. The signal is provider/account scoped; set LimitModel
// only if the provider explicitly reported a model-scoped limit.
func SignalFromEvent(ev workers.Event, own domain.Ownership, provider, accountRef string, job domain.JobID) (Signal, bool) {
	if ev.Kind != workers.EventQuota && ev.Kind != workers.EventRateLimited {
		return Signal{}, false
	}
	s := Signal{
		Ownership: own, Provider: provider, AccountRef: accountRef, Job: job,
		RateLimited: ev.Kind == workers.EventRateLimited,
		ObservedAt:  ev.Timestamp,
		Source:      "event",
	}
	if l := ev.Limit; l != nil {
		if l.ResetAt != nil {
			s.ResetAt = *l.ResetAt
		}
		if l.RetryAfter != nil {
			s.RetryAfter = *l.RetryAfter
		}
		if l.Source != workers.SourceUnknown {
			s.Source = string(l.Source)
		}
	}
	return s, true
}

// SignalFromError converts a QuotaExhausted or RateLimited adapter error. The
// error carries no reset hint, so the reset stays unknown. ok is false for any
// other error.
func SignalFromError(err error, own domain.Ownership, accountRef string, job domain.JobID, at time.Time) (Signal, bool) {
	var we *workers.Error
	if !errors.As(err, &we) || (we.Kind != workers.ErrQuotaExhausted && we.Kind != workers.ErrRateLimited) {
		return Signal{}, false
	}
	return Signal{
		Ownership: own, Provider: string(we.Provider), AccountRef: accountRef, Job: job,
		RateLimited: we.Kind == workers.ErrRateLimited,
		ObservedAt:  at,
		Source:      "error",
	}, true
}

// Action is the scheduling outcome for affected work.
type Action string

const (
	// ActionProceed: no active hold applies.
	ActionProceed Action = "proceed"
	// ActionWait: requeue with EligibleAt (known reset); no provider change.
	ActionWait Action = "wait"
	// ActionBlock: unknown reset; operator action or verified update needed.
	ActionBlock Action = "block"
	// ActionReroute: use the explicitly configured Alternative.
	ActionReroute Action = "reroute"
	// ActionRetry: temporary rate limit without a hint and no active hold;
	// bounded same-route retry by the caller. No hold is recorded.
	ActionRetry Action = "retry"
)

// Decision is the result of Observe or Decide.
type Decision struct {
	Action Action
	// EligibleAt is set for ActionWait: do not start before this time.
	EligibleAt time.Time
	// Alternative is set for ActionReroute.
	Alternative Route
	// HoldReason is a stable reason string suitable for Job.Requeue/hold.
	HoldReason string
}

// Observe records a limit signal and returns the resulting decision. Stale
// or duplicate signals (not newer than the recorded observation) never
// overwrite or clear a newer hold. Concurrent updates reload and recheck
// freshness, so a newer hold is never dropped.
func (t *Tracker) Observe(ctx context.Context, s Signal) (Decision, error) {
	if err := s.Ownership.Validate(); err != nil {
		return Decision{}, fmt.Errorf("quota: observe: %w", err)
	}
	if s.Provider == "" {
		return Decision{}, domain.Permanent(domain.KindInvalid, "provider_required", "signal requires a provider", nil)
	}
	now := t.clock.Now()
	if s.ObservedAt.IsZero() {
		s.ObservedAt = now
	}
	scope := scopeOf(s.LimitModel)
	reset := s.ResetAt
	if reset.IsZero() && s.RetryAfter > 0 {
		reset = s.ObservedAt.Add(s.RetryAfter)
	}
	reset, seen := t.correlate(s, scope, reset)
	req := Request{Ownership: s.Ownership, Provider: s.Provider, AccountRef: s.AccountRef, Model: s.LimitModel, Role: s.Role, Tried: s.Tried}

	if s.RateLimited && reset.IsZero() {
		// An active hold takes precedence over a same-route retry.
		d, err := t.Decide(ctx, req)
		if err != nil || d.Action != ActionProceed {
			return d, err
		}
		t.log.Info("rate limit without hint", "provider", s.Provider, "account", s.AccountRef)
		return Decision{Action: ActionRetry, HoldReason: "rate_limited"}, nil
	}

	for range maxCASAttempts {
		done, err := t.putHold(ctx, s, scope, reset, seen)
		if err != nil {
			return Decision{}, err
		}
		if done {
			return t.Decide(ctx, req)
		}
	}
	return Decision{}, domain.Transient(domain.KindConflict, "quota_hold_contended", "quota hold update kept conflicting", nil)
}

// putHold creates or updates the hold once. It reports false on a CAS
// conflict so the caller reloads and rechecks freshness.
func (t *Tracker) putHold(ctx context.Context, s Signal, scope string, reset time.Time, seenAttempt bool) (bool, error) {
	cur, err := t.store.GetQuotaRecord(ctx, s.Ownership.WorkspaceID, s.Provider, s.AccountRef, scope)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		rec := domain.QuotaRecord{
			ID:        ports.NewID[domain.QuotaRecordID](t.ids),
			Ownership: s.Ownership, Provider: s.Provider, AccountRef: s.AccountRef, Scope: scope,
			Version: 1,
			ResetAt: reset, LastObservedAt: s.ObservedAt, Source: s.Source,
			AffectedJobs: appendJob(nil, s.Job),
		}
		err = t.store.PutQuotaRecord(ctx, rec, 0)
	case err != nil:
		return false, fmt.Errorf("quota: load hold: %w", err)
	default:
		// Same-attempt upgrade: an explicit reset may fill in a hold that the
		// same attempt first reported without one, even at an equal timestamp.
		upgrade := seenAttempt && cur.ResetAt.IsZero() && !reset.IsZero() && cur.ClearedAt.IsZero()
		if !s.ObservedAt.After(cur.LastObservedAt) && !upgrade {
			t.log.Info("discarding stale quota signal", "provider", s.Provider, "account", s.AccountRef, "scope", scope)
			return true, nil
		}
		next := cur
		next.Version = cur.Version + 1
		if s.ObservedAt.After(cur.LastObservedAt) {
			next.LastObservedAt = s.ObservedAt
		}
		next.Source = s.Source
		next.ResetAt = reset
		next.ClearedAt = time.Time{}
		next.AffectedJobs = appendJob(slices.Clone(cur.AffectedJobs), s.Job)
		err = t.store.PutQuotaRecord(ctx, next, cur.Version)
	}
	if errors.Is(err, domain.ErrConflict) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("quota: store hold: %w", err)
	}
	t.log.Warn("provider quota hold recorded", "provider", s.Provider, "account", s.AccountRef, "scope", scope, "reset_known", !reset.IsZero())
	return true, nil
}

// correlate remembers the explicit reset reported by an attempt and returns it
// for a later signal of the same attempt that carries none. seen reports
// whether the attempt had already signalled this hold.
func (t *Tracker) correlate(s Signal, scope string, reset time.Time) (time.Time, bool) {
	if s.Attempt.IsZero() {
		return reset, false
	}
	k := attemptKey{s.Ownership.WorkspaceID, s.Provider, s.AccountRef, scope, s.Attempt}
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, seen := t.attempts[k]
	if reset.IsZero() {
		reset = prev
	}
	if len(t.attempts) >= maxAttemptMemory {
		clear(t.attempts)
	}
	t.attempts[k] = reset
	return reset, seen
}

// Request asks whether work on a route may start.
type Request struct {
	Ownership  domain.Ownership
	Provider   string
	AccountRef string
	// Model is the model about to run; model-scoped holds apply only to it.
	Model string
	// Role selects reroute rules.
	Role string
	// Tried lists routes already attempted in this incident; they are excluded
	// from reroute.
	Tried []Route
}

// Decide returns what to do for work that wants to run on the requested
// route. Holds are per provider/account; a hold scoped to a model affects only
// that model. When the route is held it reroutes only to an alternative from a
// rule matching the role and source account that is configured, available,
// unheld and not already tried; otherwise it waits (known reset) or blocks
// (unknown reset).
func (t *Tracker) Decide(ctx context.Context, r Request) (Decision, error) {
	now := t.clock.Now()
	from := Route{r.Provider, r.AccountRef, r.Model}
	hold, held, err := t.activeHold(ctx, r.Ownership.WorkspaceID, from, now)
	if err != nil {
		return Decision{}, err
	}
	if !held {
		return Decision{Action: ActionProceed}, nil
	}
	for _, rule := range t.cfg.Rules {
		if !rule.matches(r.Role, from) {
			continue
		}
		for _, alt := range rule.Alternatives {
			if sameAccount(alt, from) || slices.ContainsFunc(r.Tried, func(x Route) bool { return sameAccount(x, alt) }) {
				continue
			}
			if t.available == nil || !t.available(ctx, alt) {
				continue
			}
			_, altHeld, err := t.activeHold(ctx, r.Ownership.WorkspaceID, alt, now)
			if err != nil {
				return Decision{}, err
			}
			if altHeld {
				continue
			}
			t.log.Info("quota reroute to configured alternative", "from", r.Provider, "to", alt.Provider, "role", r.Role, "reason", "quota_reroute")
			return Decision{Action: ActionReroute, Alternative: alt, HoldReason: "quota_reroute"}, nil
		}
	}
	if hold.ResetAt.IsZero() {
		return Decision{Action: ActionBlock, HoldReason: "quota_unknown_reset"}, nil
	}
	return Decision{Action: ActionWait, EligibleAt: hold.ResetAt, HoldReason: "quota_wait"}, nil
}

func sameAccount(a, b Route) bool {
	return a.Provider == b.Provider && a.AccountRef == b.AccountRef
}

// Clear ends a hold on an authorized retry or verified provider update. It is
// idempotent for an absent or already-cleared hold.
func (t *Tracker) Clear(ctx context.Context, ws domain.WorkspaceID, provider, accountRef, model string) error {
	cur, err := t.store.GetQuotaRecord(ctx, ws, provider, accountRef, scopeOf(model))
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("quota: clear: %w", err)
	}
	if !cur.ClearedAt.IsZero() {
		return nil
	}
	cur.ClearedAt = t.clock.Now()
	if err := t.store.PutQuotaRecord(ctx, cur, cur.Version); err != nil {
		return fmt.Errorf("quota: clear: %w", err)
	}
	return nil
}

// RecordUsage persists a bounded usage observation. Absent measurements are
// stored as unknown (Known=false), never as zero, and values are never
// derived from runtime or text. Duplicates by (run, seq) are ignored by the
// store.
func (t *Tracker) RecordUsage(ctx context.Context, own domain.Ownership, run domain.RunID, seq int64, route Route, u workers.Usage, at time.Time) error {
	if err := own.Validate(); err != nil {
		return fmt.Errorf("quota: record usage: %w", err)
	}
	obs := domain.UsageObservation{
		ID:        ports.NewID[domain.UsageObservationID](t.ids),
		Ownership: own, RunID: run, Seq: seq,
		Provider: route.Provider, AccountRef: route.AccountRef, Model: route.Model,
		ObservedAt: at, WindowStart: u.IntervalStart, WindowEnd: u.IntervalEnd,
		Unit: u.Unit, Provenance: provenance(u.Source),
		Complete: u.Complete == workers.Supported,
	}
	if u.Input != nil || u.Output != nil {
		obs.Known = true
		if u.Input != nil {
			obs.Value += float64(*u.Input)
		}
		if u.Output != nil {
			obs.Value += float64(*u.Output)
		}
	}
	if err := t.store.RecordUsage(ctx, obs); err != nil {
		return fmt.Errorf("quota: record usage: %w", err)
	}
	return nil
}

func (t *Tracker) activeHold(ctx context.Context, ws domain.WorkspaceID, r Route, now time.Time) (domain.QuotaRecord, bool, error) {
	recs, err := t.store.ListQuotaRecords(ctx, ws)
	if err != nil {
		return domain.QuotaRecord{}, false, fmt.Errorf("quota: list holds: %w", err)
	}
	var best domain.QuotaRecord
	found := false
	for _, q := range recs {
		if q.Provider != r.Provider || q.AccountRef != r.AccountRef || !q.Active(now) {
			continue
		}
		if q.Scope != ProviderScope && q.Scope != r.Model {
			continue
		}
		// Prefer a hold with a known, latest reset; unknown reset dominates.
		if !found || q.ResetAt.IsZero() || (!best.ResetAt.IsZero() && q.ResetAt.After(best.ResetAt)) {
			best, found = q, true
		}
	}
	return best, found, nil
}

func scopeOf(model string) string {
	if model == "" {
		return ProviderScope
	}
	return model
}

func appendJob(jobs []domain.JobID, j domain.JobID) []domain.JobID {
	if j.IsZero() || slices.Contains(jobs, j) {
		return jobs
	}
	return append(jobs, j)
}

func provenance(p workers.Provenance) string {
	if p == workers.SourceProvider {
		return "provider"
	}
	return "adapter"
}
