package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
)

// secrets resolves config.SecretRef values and remembers every resolved value
// so logs and untrusted output can be scrubbed of it.
type secrets struct {
	mu     sync.RWMutex
	values []string
	getenv func(string) string
	read   func(string) ([]byte, error)
}

func newSecrets() *secrets { return &secrets{getenv: os.Getenv, read: os.ReadFile} }

// resolve returns the secret value. An unset reference yields "" without
// error; name labels errors and never includes the value.
func (s *secrets) resolve(name string, ref config.SecretRef) (string, error) {
	var v string
	switch {
	case ref.File != "":
		b, err := s.read(ref.File)
		if err != nil {
			return "", fmt.Errorf("read secret %s: %w", name, err)
		}
		v = strings.TrimSpace(string(b))
	case ref.Env != "":
		v = strings.TrimSpace(s.getenv(ref.Env))
	default:
		return "", nil
	}
	if v == "" {
		return "", fmt.Errorf("secret %s is empty", name)
	}
	s.remember(v)
	return v, nil
}

func (s *secrets) remember(v string) {
	if len(v) < 6 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = append(s.values, v)
	if strings.Contains(v, "\n") {
		for _, line := range strings.Split(v, "\n") {
			if line = strings.TrimSpace(line); len(line) >= 16 {
				s.values = append(s.values, line)
			}
		}
	}
}

// redact removes known secret values and common credential shapes.
func (s *secrets) redact(in string) string {
	if s != nil {
		s.mu.RLock()
		for _, v := range s.values {
			in = strings.ReplaceAll(in, v, "[REDACTED]")
		}
		s.mu.RUnlock()
	}
	return chat.DefaultRedact(in)
}

// redactHandler scrubs string attributes and messages before they reach the
// underlying handler. Attributes with sensitive keys are dropped entirely.
type redactHandler struct {
	next    slog.Handler
	secrets *secrets
}

func newLogger(w io.Writer, level slog.Level, s *secrets) *slog.Logger {
	return slog.New(&redactHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}), secrets: s})
}

func (h *redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *redactHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, h.secrets.redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.attr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *redactHandler) WithAttrs(as []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(as))
	for i, a := range as {
		clean[i] = h.attr(a)
	}
	return &redactHandler{next: h.next.WithAttrs(clean), secrets: h.secrets}
}

func (h *redactHandler) WithGroup(name string) slog.Handler {
	return &redactHandler{next: h.next.WithGroup(name), secrets: h.secrets}
}

var sensitiveKeys = []string{"token", "secret", "password", "passwd", "authorization", "private_key", "auth_key", "dsn", "cookie"}

func (h *redactHandler) attr(a slog.Attr) slog.Attr {
	k := strings.ToLower(a.Key)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return slog.String(a.Key, "[REDACTED]")
		}
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.secrets.redact(v.String()))
	case slog.KindGroup:
		g := v.Group()
		clean := make([]any, len(g))
		for i, x := range g {
			clean[i] = h.attr(x)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, h.secrets.redact(err.Error()))
		}
		return slog.String(a.Key, h.secrets.redact(fmt.Sprint(v.Any())))
	}
	return slog.Attr{Key: a.Key, Value: v}
}
