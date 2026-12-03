package domain

import (
	"errors"
	"strings"
)

// ErrorKind classifies a failure. Each kind is itself an error so callers can
// test with errors.Is(err, domain.ErrNotFound).
type ErrorKind string

// Error kinds.
const (
	// KindInvalid: malformed or semantically invalid input.
	KindInvalid ErrorKind = "invalid"
	// KindNotFound: the record does not exist in the caller's workspace. Also
	// returned for records in another workspace so existence is not leaked.
	KindNotFound ErrorKind = "not_found"
	// KindConflict: a uniqueness or optimistic-concurrency (version) conflict.
	KindConflict ErrorKind = "conflict"
	// KindUnauthenticated: missing, invalid, or unverifiable source identity.
	KindUnauthenticated ErrorKind = "unauthenticated"
	// KindPermissionDenied: authenticated, but not authorized for the action.
	KindPermissionDenied ErrorKind = "permission_denied"
	// KindFailedPrecondition: the operation is not allowed in the current
	// state (for example an illegal job transition or a stale gate token).
	KindFailedPrecondition ErrorKind = "failed_precondition"
	// KindUnavailable: a dependency is temporarily unavailable.
	KindUnavailable ErrorKind = "unavailable"
	// KindQuotaExhausted: a provider quota or rate limit was reached.
	KindQuotaExhausted ErrorKind = "quota_exhausted"
	// KindInternal: an unexpected internal failure.
	KindInternal ErrorKind = "internal"
)

// Sentinels for errors.Is.
var (
	ErrInvalid            error = KindInvalid
	ErrNotFound           error = KindNotFound
	ErrConflict           error = KindConflict
	ErrUnauthenticated    error = KindUnauthenticated
	ErrPermissionDenied   error = KindPermissionDenied
	ErrFailedPrecondition error = KindFailedPrecondition
	ErrUnavailable        error = KindUnavailable
	ErrQuotaExhausted     error = KindQuotaExhausted
	ErrInternal           error = KindInternal
)

func (k ErrorKind) Error() string { return string(k) }

// Error is a typed domain error. Code is a stable, machine-readable reason
// code (for example "approval_timeout"); Message is safe to show to an
// authorized user and must never contain secrets. Retryable distinguishes
// transient failures from permanent ones.
type Error struct {
	Kind      ErrorKind
	Code      string
	Message   string
	Retryable bool
	Err       error
}

// Permanent returns a non-retryable error. cause may be nil.
func Permanent(kind ErrorKind, code, message string, cause error) *Error {
	return &Error{Kind: kind, Code: code, Message: message, Err: cause}
}

// Transient returns a retryable error. cause may be nil.
func Transient(kind ErrorKind, code, message string, cause error) *Error {
	return &Error{Kind: kind, Code: code, Message: message, Retryable: true, Err: cause}
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(string(e.Kind))
	if e.Code != "" {
		b.WriteString(" (" + e.Code + ")")
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	if e.Err != nil {
		b.WriteString(": " + e.Err.Error())
	}
	return b.String()
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// Is matches the error's kind sentinel.
func (e *Error) Is(target error) bool {
	k, ok := target.(ErrorKind)
	return ok && k == e.Kind
}

// KindOf returns the kind of the first *Error in err's chain, a bare
// ErrorKind sentinel, or KindInternal for any other non-nil error.
func KindOf(err error) ErrorKind {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	var k ErrorKind
	if errors.As(err, &k) {
		return k
	}
	return KindInternal
}

// CodeOf returns the reason code of the first *Error in err's chain.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// IsRetryable reports whether err was explicitly marked transient. Unknown
// errors are treated as permanent so they fail closed rather than loop.
func IsRetryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Retryable
}
