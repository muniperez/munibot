package seed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
)

// Stage is one ordered, idempotent step of a seed run. Provider adapters and
// host bootstrap steps implement Stage; the engine owns ordering, journaling,
// retries, and state transitions.
//
// Contract:
//
//   - Name is stable across releases; it keys journal records.
//   - Phase is the lifecycle state the run is in while the stage executes.
//     Stages must be registered in non-decreasing phase order.
//   - Describe is read-only. It may inspect provider or host state but must
//     not create, update, or delete anything, issue credentials, or join a
//     node. It must not resolve secrets it would print, and must never put
//     secret values in the returned plan.
//   - Check reports whether the stage's postcondition already holds. It is
//     called before every Apply and before every retry, so it must detect a
//     mutation whose response was lost (for example by looking up a
//     resource by its run label) rather than assume it did not happen.
//   - Apply converges toward the postcondition idempotently. It must record
//     provider IDs with [StageContext.RecordResource] as soon as they are
//     known, before waiting on long operations. Return errors wrapped with
//     [Transient], [Uncertain], [NeedsOperator], or [Terminal] to control
//     retry and run state.
//   - Reconciliation restores journal records. A process can die after a
//     provider mutation but before RecordResource or RecordOutput is
//     durable. So whenever Check finds the postcondition satisfied, it must
//     (re)record every resource in its StagePlan.Resources (matched by kind
//     and name, with created=true only for resources labeled with this run
//     ID) and every key in StagePlan.Outputs. Recording is idempotent: an
//     identical record is not journaled twice. The engine refuses to mark a
//     stage succeeded while a declared resource or output is missing
//     (ErrMissingRecord), and re-runs a completed stage on resume if its
//     records are incomplete.
//   - Errors may be redacted by the engine before they are journaled or
//     returned; stages should still avoid including secret values.
type Stage interface {
	Name() string
	Phase() State
	Describe(ctx context.Context, pc PlanContext) (StagePlan, error)
	Check(ctx context.Context, sc *StageContext) (bool, error)
	Apply(ctx context.Context, sc *StageContext) error
}

// PlanContext is passed to [Stage.Describe].
type PlanContext struct {
	RunID  string
	Inputs Inputs
	Logger *slog.Logger
}

// StageContext is passed to [Stage.Check] and [Stage.Apply]. It is valid
// only for the duration of the call.
type StageContext struct {
	RunID   string
	Plan    *Plan
	Stage   StagePlan
	Attempt int
	Logger  *slog.Logger

	engine *Engine
	run    *Run
}

// Output returns a value recorded by this or an earlier stage of the run.
func (sc *StageContext) Output(key string) (string, bool) {
	v, ok := sc.run.Outputs[key]
	return v, ok
}

// Outputs returns a copy of all recorded outputs.
func (sc *StageContext) Outputs() map[string]string {
	return maps.Clone(sc.run.Outputs)
}

// RecordOutput durably journals a non-secret key/value output, such as a
// server IP, for later stages and resume. Values are redacted against known
// secrets before they are written.
func (sc *StageContext) RecordOutput(ctx context.Context, key, value string) error {
	value = sc.engine.redactor.redact(value)
	if v, ok := sc.run.Outputs[key]; ok && v == value {
		return nil
	}
	if _, err := sc.engine.append(ctx, Event{
		RunID: sc.RunID, Type: EventOutputRecorded, Stage: sc.Stage.Name, Key: key, Value: value,
	}); err != nil {
		return fmt.Errorf("record output %q: %w", key, err)
	}
	sc.run.Outputs[key] = value
	return nil
}

// RecordResource durably attributes a provider resource to this run. Set
// created when this run created it so that orphan reports and future
// destroy plans can distinguish it from pre-existing resources.
func (sc *StageContext) RecordResource(ctx context.Context, kind, name, externalID string, created bool) error {
	ref := ResourceRef{Stage: sc.Stage.Name, Kind: kind, Name: name, ExternalID: externalID, Created: created}
	for _, existing := range sc.run.Resources {
		if existing == ref || (existing.Kind == kind && existing.ExternalID == externalID && existing.Stage == ref.Stage &&
			existing.Name == name && existing.Created && !created) {
			return nil
		}
	}
	if _, err := sc.engine.append(ctx, Event{RunID: sc.RunID, Type: EventResourceRecorded, Stage: sc.Stage.Name, Resource: &ref}); err != nil {
		return fmt.Errorf("record resource %s/%s: %w", kind, name, err)
	}
	sc.run.Resources = upsertResource(sc.run.Resources, ref)
	return nil
}

// Secret resolves the secret declared in the plan for purpose. Undeclared
// purposes are rejected so a stage cannot broaden the approved plan. The
// value is registered for redaction in all subsequent journal writes.
func (sc *StageContext) Secret(ctx context.Context, purpose string) (Secret, error) {
	ref, ok := sc.Plan.Secret(purpose)
	if !ok {
		return Secret{}, fmt.Errorf("%w: %q", ErrUndeclaredSecret, purpose)
	}
	if sc.engine.secrets == nil {
		return Secret{}, NeedsOperator(fmt.Errorf("no secret source configured for %q", purpose))
	}
	s, err := sc.engine.secrets.Resolve(ctx, ref)
	if err != nil {
		err = fmt.Errorf("resolve secret %q from %s: %w", purpose, ref.Source, err)
		// A missing or unresolvable reference needs the operator; sources
		// signal retryable failures by returning an already classified error.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, ErrTransient) || errors.Is(err, ErrUncertain) || errors.Is(err, ErrTerminal) || errors.Is(err, ErrNeedsOperator) {
			return Secret{}, err
		}
		return Secret{}, NeedsOperator(err)
	}
	sc.engine.redactor.add(s.Reveal())
	return s, nil
}

// Redact replaces known secret values in s. Stages should use it for any
// provider or host output they log.
func (sc *StageContext) Redact(s string) string { return sc.engine.redactor.redact(s) }
