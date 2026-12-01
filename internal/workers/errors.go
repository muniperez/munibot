package workers

import "fmt"

// ErrorKind is a machine-readable category and an errors.Is target.
type ErrorKind string

func (k ErrorKind) Error() string { return string(k) }

const (
	ErrProviderUnavailable    ErrorKind = "provider_unavailable"
	ErrTransportUnavailable   ErrorKind = "transport_unavailable"
	ErrAuthenticationRequired ErrorKind = "authentication_required"
	ErrAuthenticationRejected ErrorKind = "authentication_rejected"
	ErrConfigurationInvalid   ErrorKind = "configuration_invalid"
	ErrCapabilityUnsupported  ErrorKind = "capability_unsupported"
	ErrPermissionDenied       ErrorKind = "permission_denied"
	ErrQuotaExhausted         ErrorKind = "quota_exhausted"
	ErrRateLimited            ErrorKind = "rate_limited"
	ErrNetworkFailure         ErrorKind = "network_failure"
	ErrStartupTimeout         ErrorKind = "startup_timeout"
	ErrSessionFailed          ErrorKind = "session_failed"
	ErrResumeUnsupported      ErrorKind = "resume_unsupported"
	ErrResumeExpired          ErrorKind = "resume_expired"
	ErrCancelled              ErrorKind = "cancelled"
	ErrOutputProtocolInvalid  ErrorKind = "output_protocol_invalid"
	ErrInternalAdapter        ErrorKind = "internal_adapter_error"
)

// Error carries safe, bounded metadata. Never copy raw CLI output into
// Diagnostic or ProviderCode. Cause is available to Go callers via errors.Is
// and errors.As but is not rendered or serialized; never persist it.
type Error struct {
	Kind         ErrorKind
	Provider     ProviderID `json:",omitempty"`
	Transport    Transport  `json:",omitempty"`
	Retryable    bool
	Diagnostic   string `json:",omitempty"`
	ProviderCode string `json:",omitempty"`
	Cause        error  `json:"-"`
}

func (e *Error) Error() string {
	if e.Diagnostic != "" {
		return fmt.Sprintf("%s: %s", e.Kind, e.Diagnostic)
	}
	return e.Kind.Error()
}

func (e *Error) Is(target error) bool {
	kind, ok := target.(ErrorKind)
	return ok && e.Kind == kind
}

func (e *Error) Unwrap() error { return e.Cause }
