package acp

import (
	"context"
	"errors"
	"strconv"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

// ACP and JSON-RPC error codes with a protocol-defined meaning.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeAuthRequired   = -32000
	codeCancelled      = -32800
)

func retryable(kind workers.ErrorKind) bool {
	switch kind {
	case workers.ErrNetworkFailure, workers.ErrRateLimited, workers.ErrStartupTimeout:
		return true
	}
	return false
}

func (w *Worker) failure(kind workers.ErrorKind, diagnostic string, cause error) *workers.Error {
	w.invalidateOnAuth(kind)
	return &workers.Error{
		Kind: kind, Provider: w.cfg.Provider, Transport: workers.ACP,
		Retryable: retryable(kind), Diagnostic: diagnostic, Cause: cause,
	}
}

func (w *Worker) invalidateOnAuth(kind workers.ErrorKind) {
	if kind == workers.ErrAuthenticationRequired || kind == workers.ErrAuthenticationRejected {
		w.cfg.AuthCache.Invalidate(w.cfg.AuthAccount)
	}
}

func (w *Worker) retag(e *workers.Error) *workers.Error {
	w.invalidateOnAuth(e.Kind)
	copy := *e
	copy.Provider, copy.Transport = w.cfg.Provider, workers.ACP
	return &copy
}

// classify maps an SDK, hook or transport error to a typed contract error.
// It never copies provider messages or data into the diagnostic.
func (w *Worker) classify(err error, c *conn, diagnostic string) *workers.Error {
	var typed *workers.Error
	if errors.As(err, &typed) {
		return w.retag(typed)
	}
	if c != nil && c.framed.violated() {
		return w.failure(workers.ErrOutputProtocolInvalid, "agent wrote malformed or oversized ACP output", err)
	}
	if c != nil && c.disconnected() {
		return w.failure(workers.ErrSessionFailed, "agent process exited or closed the ACP connection", err)
	}
	var re *acpsdk.RequestError
	if !errors.As(err, &re) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return w.failure(workers.ErrCancelled, diagnostic, err)
		}
		return w.failure(workers.ErrInternalAdapter, diagnostic, err)
	}
	kind, ok := workers.ErrorKind(""), false
	if w.cfg.ClassifyError != nil {
		kind, ok = w.cfg.ClassifyError(re)
	}
	if !ok {
		switch re.Code {
		case codeAuthRequired:
			kind = workers.ErrAuthenticationRequired
		case codeCancelled:
			kind = workers.ErrCancelled
		case codeParseError, codeInvalidRequest, codeInvalidParams:
			kind = workers.ErrOutputProtocolInvalid
		case codeMethodNotFound:
			kind = workers.ErrCapabilityUnsupported
		default:
			kind = workers.ErrSessionFailed
		}
	}
	e := w.failure(kind, diagnostic, err)
	e.ProviderCode = strconv.Itoa(re.Code)
	return e
}

// classifyStartup prefers the context outcome over the transport symptom: a
// startup deadline or caller cancellation usually surfaces as a disconnect.
func (w *Worker) classifyStartup(err error, parent, startup context.Context, c *conn, diagnostic string) *workers.Error {
	if parent.Err() != nil {
		return w.failure(workers.ErrCancelled, "startup cancelled", parent.Err())
	}
	if errors.Is(startup.Err(), context.DeadlineExceeded) {
		return w.failure(workers.ErrStartupTimeout, "ACP startup did not complete in time", startup.Err())
	}
	return w.classify(err, c, diagnostic)
}
