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

// Config is the explicit operator quota policy.
type Config struct {
	// Alternatives maps a provider to the ordered list of routes that may
	// replace it when it is exhausted. Providers without an entry never reroute.
	Alternatives map[string][]Route
}

// Validate rejects routes that would silently substitute OpenCode.
func (c Config) Validate() error {
	for p, alts := range c.Alternatives {
		if p == string(workers.ProviderOpenCode) {
			return fmt.Errorf("quota: opencode cannot have quota alternatives configured")
		}
		for _, a := range alts {
			if a.Provider == "" {
				return fmt.Errorf("quota: alternative for %q has no provider", p)
			}
			if a.Provider == string(workers.ProviderOpenCode) {
				return fmt.Errorf("quota: alternative for %q: opencode is never a quota fallback", p)
			}
		}
	}
	return nil
}

// AvailabilityFunc reports whether a configured alternative's native CLI and
// account are installed, authenticated, and verified right now.
type AvailabilityFunc func(ctx context.Context, r Route) bool

// Tracker records usage and limit holds and makes wait/reroute decisions.
type Tracker struct {
	store     ports.QuotaRepository
	clock     ports.Clock
	ids       ports.IDGenerator
	cfg       Config
	available AvailabilityFunc
	log       *slog.Logger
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
	return &Tracker{store: store, clock: clock, ids: ids, cfg: cfg, available: available, log: log}, nil
}

// Signal is a normalized limit observation.
type Signal struct {
	Ownership  domain.Ownership
	Provider   string
	AccountRef string
	// Model, when set, scopes the hold to that model; otherwise ProviderScope.
	Model string
	Job   domain.JobID
	// RateLimited marks a temporary rate limit. Without a reset or retry hint
	// it does not create a hold (same-route bounded retry applies).
	RateLimited bool
	ObservedAt  time.Time
	ResetAt     time.Time
	RetryAfter  time.Duration
	Source      string
}

// SignalFromEvent converts a Quota/RateLimited worker event. ok is false for
// other event kinds or events without limit data.
func SignalFromEvent(ev workers.Event, own domain.Ownership, provider, accountRef, model string, job domain.JobID) (Signal, bool) {
	if ev.Kind != workers.EventQuota && ev.Kind != workers.EventRateLimited {
		return Signal{}, false
	}
	s := Signal{
		Ownership: own, Provider: provider, AccountRef: accountRef, Model: model, Job: job,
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
func SignalFromError(err error, own domain.Ownership, accountRef, model string, job domain.JobID, at time.Time) (Signal, bool) {
	var we *workers.Error
	if !errors.As(err, &we) || (we.Kind != workers.ErrQuotaExhausted && we.Kind != workers.ErrRateLimited) {
		return Signal{}, false
	}
	return Signal{
		Ownership: own, Provider: string(we.Provider), AccountRef: accountRef, Model: model, Job: job,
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
	// ActionRetry: temporary rate limit without a hint; bounded same-route
	// retry by the caller. No hold is recorded.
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
// overwrite or clear a newer hold.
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
	reset := s.ResetAt
	if reset.IsZero() && s.RetryAfter > 0 {
		reset = s.ObservedAt.Add(s.RetryAfter)
	}
	if s.RateLimited && reset.IsZero() {
		t.log.Info("rate limit without hint", "provider", s.Provider, "account", s.AccountRef)
		return Decision{Action: ActionRetry, HoldReason: "rate_limited"}, nil
	}

	scope := scopeOf(s.Model)
	cur, err := t.store.GetQuotaRecord(ctx, s.Ownership.WorkspaceID, s.Provider, s.AccountRef, scope)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		rec := domain.QuotaRecord{
			ID:        ports.NewID[domain.QuotaRecordID](t.ids),
			Ownership: s.Ownership, Provider: s.Provider, AccountRef: s.AccountRef, Scope: scope,
			ResetAt: reset, LastObservedAt: s.ObservedAt, Source: s.Source,
			AffectedJobs: appendJob(nil, s.Job),
		}
		if err := t.store.PutQuotaRecord(ctx, rec, 0); err != nil {
			return Decision{}, fmt.Errorf("quota: create hold: %w", err)
		}
	case err != nil:
		return Decision{}, fmt.Errorf("quota: load hold: %w", err)
	default:
		if !s.ObservedAt.After(cur.LastObservedAt) {
			t.log.Info("discarding stale quota signal", "provider", s.Provider, "account", s.AccountRef, "scope", scope)
			// Still affected by the existing hold, if it is active.
			return t.Decide(ctx, Request{Ownership: s.Ownership, Provider: s.Provider, AccountRef: s.AccountRef, Model: s.Model})
		}
		next := cur
		next.LastObservedAt = s.ObservedAt
		next.Source = s.Source
		next.ResetAt = reset
		next.ClearedAt = time.Time{}
		next.AffectedJobs = appendJob(slices.Clone(cur.AffectedJobs), s.Job)
		if err := t.store.PutQuotaRecord(ctx, next, cur.Version); err != nil {
			return Decision{}, fmt.Errorf("quota: update hold: %w", err)
		}
	}
	t.log.Warn("provider quota hold recorded", "provider", s.Provider, "account", s.AccountRef, "scope", scope, "reset_known", !reset.IsZero())
	return t.Decide(ctx, Request{Ownership: s.Ownership, Provider: s.Provider, AccountRef: s.AccountRef, Model: s.Model})
}

// Request asks whether work on a route may start.
type Request struct {
	Ownership  domain.Ownership
	Provider   string
	AccountRef string
	Model      string
}

// Decide returns what to do for work that wants to run on the requested
// route. Holds are per provider/account; a hold scoped to a model affects only
// that model. When the route is held it reroutes only to an explicitly
// configured, available, unheld alternative; otherwise it waits (known reset)
// or blocks (unknown reset).
func (t *Tracker) Decide(ctx context.Context, r Request) (Decision, error) {
	now := t.clock.Now()
	hold, held, err := t.activeHold(ctx, r.Ownership.WorkspaceID, Route{r.Provider, r.AccountRef, r.Model}, now)
	if err != nil {
		return Decision{}, err
	}
	if !held {
		return Decision{Action: ActionProceed}, nil
	}
	for _, alt := range t.cfg.Alternatives[r.Provider] {
		if alt.Provider == string(workers.ProviderOpenCode) {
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
		t.log.Info("quota reroute to configured alternative", "from", r.Provider, "to", alt.Provider, "reason", "quota_reroute")
		return Decision{Action: ActionReroute, Alternative: alt, HoldReason: "quota_reroute"}, nil
	}
	if hold.ResetAt.IsZero() {
		return Decision{Action: ActionBlock, HoldReason: "quota_unknown_reset"}, nil
	}
	return Decision{Action: ActionWait, EligibleAt: hold.ResetAt, HoldReason: "quota_wait"}, nil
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
