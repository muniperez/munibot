// Package seed is the provider-neutral engine behind `munibot seed`.
//
// It implements the plan, digest, approval, journal, resume, and failure
// behavior described in docs/specs/seed.md. Provider adapters (for example
// internal/seed/hetzner) and host bootstrap steps (internal/seed/bootstrap)
// plug in as [Stage] implementations; the engine never calls a provider or a
// host directly.
//
// # Lifecycle
//
//  1. [Engine.Plan] asks every stage to [Stage.Describe] its intended effects
//     read-only, assembles a [Plan], computes its [Digest], and journals the
//     run in state [StatePlanned]. Nothing outside the journal is mutated.
//  2. [Engine.Apply] takes the digest the operator approved. It rejects a
//     missing, malformed, mismatched, or stale digest before any mutation,
//     records the approval, and runs the stages in order.
//  3. For each stage the engine first calls [Stage.Check]. A satisfied
//     postcondition is recorded and skipped; otherwise [Stage.Apply] runs and
//     the postcondition is checked again. Transient and uncertain failures are
//     reconciled with Check before a bounded, backed-off retry.
//  4. [Engine.Resume] continues an interrupted, blocked, or recoverably failed
//     run with the same approved digest, starting from the first stage whose
//     postcondition no longer holds.
//
// Rollback is never implicit. A failure keeps every created resource and the
// journal intact and reports them in a [FailureReport]; destroying resources
// requires a separate, explicitly approved plan.
//
// # Secrets
//
// Plans, digests, and journal events contain only [SecretRef] references.
// Stages obtain secret values through [StageContext.Secret], which only
// resolves references declared in the approved plan and registers each value
// with a redactor applied to every journaled error and output.
package seed
