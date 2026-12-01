package seed

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
)

const redacted = "[REDACTED]"

// Secret holds a resolved secret value. Its String, GoString, MarshalJSON,
// and LogValue methods never reveal the value; call Reveal at the point of
// use only.
type Secret struct {
	value string
}

// NewSecret wraps a secret value.
func NewSecret(value string) Secret { return Secret{value: value} }

// Reveal returns the secret value.
func (s Secret) Reveal() string { return s.value }

// String implements fmt.Stringer without revealing the value.
func (s Secret) String() string { return redacted }

// GoString implements fmt.GoStringer without revealing the value.
func (s Secret) GoString() string { return redacted }

// MarshalJSON never reveals the value.
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// LogValue implements slog.LogValuer without revealing the value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// SecretSource resolves secret references for the local seed process, for
// example from a protected prompt, environment variable, or secret store.
// Implementations must not log or persist values.
type SecretSource interface {
	Resolve(ctx context.Context, ref SecretRef) (Secret, error)
}

// SecretSourceFunc adapts a function to [SecretSource].
type SecretSourceFunc func(ctx context.Context, ref SecretRef) (Secret, error)

// Resolve calls f.
func (f SecretSourceFunc) Resolve(ctx context.Context, ref SecretRef) (Secret, error) {
	return f(ctx, ref)
}

// redactor replaces every registered secret value in strings.
type redactor struct {
	mu     sync.RWMutex
	values []string
}

func (r *redactor) add(v string) {
	if v == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.values {
		if existing == v {
			return
		}
	}
	r.values = append(r.values, v)
	// Replace longer values first so a secret containing another is fully
	// redacted.
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

func (r *redactor) redact(s string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, redacted)
	}
	return s
}
