package seed

import (
	"errors"
	"fmt"
)

// Sentinel errors returned by the engine. Use errors.Is to test for them.
var (
	ErrInvalidPlan      = errors.New("seed: invalid plan")
	ErrUnsupportedPlan  = errors.New("seed: unsupported plan version")
	ErrRunNotFound      = errors.New("seed: run not found")
	ErrMissingDigest    = errors.New("seed: approval digest is required")
	ErrMalformedDigest  = errors.New("seed: malformed digest")
	ErrDigestMismatch   = errors.New("seed: digest does not match the plan")
	ErrStalePlan        = errors.New("seed: plan is stale; re-plan and approve again")
	ErrPlanBlocked      = errors.New("seed: plan has unresolved blockers")
	ErrInvalidState     = errors.New("seed: operation not allowed in current run state")
	ErrUndeclaredSecret = errors.New("seed: secret is not declared in the plan")
	ErrPostcondition    = errors.New("seed: stage postcondition not satisfied after apply")
	// ErrRunLocked is returned when another invocation holds the run lock.
	ErrRunLocked = errors.New("seed: run is locked by another seed invocation")
	// ErrJournalCorrupt is matched by a [*CorruptJournalError].
	ErrJournalCorrupt = errors.New("seed: journal is corrupt")
	// ErrRecordTooLarge is returned when an event exceeds MaxRecordSize.
	ErrRecordTooLarge = errors.New("seed: journal record too large")
	// ErrMissingRecord is returned when a stage reports success without
	// having journaled the resources or outputs its plan declares.
	ErrMissingRecord = errors.New("seed: stage succeeded without recording declared resources or outputs")
)

// Failure classes a [Stage] can attach to its errors with [Transient],
// [Uncertain], [NeedsOperator], or [Terminal]. Unclassified errors stop the
// run as failed_recoverable without retry.
var (
	// ErrTransient marks a failure that may succeed on retry.
	ErrTransient = errors.New("transient failure")
	// ErrUncertain marks a mutation whose outcome is unknown, such as a
	// timeout after a create request. The engine reconciles with Check before
	// any retry.
	ErrUncertain = errors.New("uncertain outcome")
	// ErrNeedsOperator marks validation, authorization, or incompatible-state
	// failures that require operator action. The run becomes blocked.
	ErrNeedsOperator = errors.New("operator action required")
	// ErrTerminal marks a failure that resume cannot fix. The run becomes
	// failed_terminal.
	ErrTerminal = errors.New("terminal failure")
	// ErrRecoverable is matched by a [FailureReport] for a run left in
	// failed_recoverable.
	ErrRecoverable = errors.New("recoverable failure")
)

type classified struct {
	class error
	err   error
}

func (c *classified) Error() string { return c.err.Error() }
func (c *classified) Unwrap() []error {
	return []error{c.class, c.err}
}

func classify(class, err error) error {
	if err == nil {
		return nil
	}
	return &classified{class: class, err: err}
}

// Transient marks err as retryable.
func Transient(err error) error { return classify(ErrTransient, err) }

// Uncertain marks err as an unknown mutation outcome.
func Uncertain(err error) error { return classify(ErrUncertain, err) }

// NeedsOperator marks err as requiring operator action.
func NeedsOperator(err error) error { return classify(ErrNeedsOperator, err) }

// Terminal marks err as not recoverable by resume.
func Terminal(err error) error { return classify(ErrTerminal, err) }

// StaleError reports which effect-bearing fields changed since approval.
type StaleError struct {
	Changes []Change
}

func (e *StaleError) Error() string {
	return fmt.Sprintf("%v: %d effect-bearing field(s) changed", ErrStalePlan, len(e.Changes))
}

func (e *StaleError) Unwrap() error { return ErrStalePlan }

// BlockedError lists failing blocking checks.
type BlockedError struct {
	Blockers []Check
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%v: %d blocking check(s) failed", ErrPlanBlocked, len(e.Blockers))
}

func (e *BlockedError) Unwrap() error { return ErrPlanBlocked }

// FailureReport is returned when a run stops on a stage failure. Its message
// is redacted. No resources are deleted on failure; Retained lists every
// resource the run has attributed to itself so the operator can resume,
// repair, or plan an explicit destroy.
type FailureReport struct {
	RunID     string
	State     State
	Stage     string
	Message   string
	Completed []string
	Retained  []ResourceRef

	class error
}

func (f *FailureReport) Error() string {
	return fmt.Sprintf("seed run %s is %s at stage %q: %s", f.RunID, f.State, f.Stage, f.Message)
}

// Unwrap returns the failure class: [ErrNeedsOperator], [ErrTerminal], or
// [ErrRecoverable]. The underlying stage error is not exposed, so callers
// cannot accidentally print an unredacted message.
func (f *FailureReport) Unwrap() error { return f.class }

// CorruptJournalError reports an inconsistent journal. The run must not be
// applied or resumed until the journal is repaired.
type CorruptJournalError struct {
	RunID  string
	Seq    int64
	Reason string
}

func (e *CorruptJournalError) Error() string {
	return fmt.Sprintf("%v: run %s event %d: %s", ErrJournalCorrupt, e.RunID, e.Seq, e.Reason)
}

func (e *CorruptJournalError) Unwrap() error { return ErrJournalCorrupt }

// sanitizedError carries a redacted message and only the failure-class
// sentinels of the original error, so the unredacted text cannot leak
// through Unwrap.
type sanitizedError struct {
	msg     string
	classes []error
}

func (e *sanitizedError) Error() string   { return e.msg }
func (e *sanitizedError) Unwrap() []error { return e.classes }

var classSentinels = []error{
	ErrTransient, ErrUncertain, ErrNeedsOperator, ErrTerminal, ErrPostcondition,
	ErrMissingRecord, ErrUndeclaredSecret,
}

func sanitize(r *redactor, err error) error {
	if err == nil {
		return nil
	}
	out := &sanitizedError{msg: r.redact(err.Error())}
	for _, c := range classSentinels {
		if errors.Is(err, c) {
			out.classes = append(out.classes, c)
		}
	}
	return out
}
