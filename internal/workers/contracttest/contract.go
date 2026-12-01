// Package contracttest runs shared offline conformance checks against adapters
// driven by a deterministic fake CLI or protocol peer. It never uses real
// credentials or a provider account.
package contracttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

type Scenario string

const (
	Ready             Scenario = "ready"
	MissingCLI        Scenario = "missing_cli"
	WrongVersion      Scenario = "wrong_version"
	Unauthenticated   Scenario = "unauthenticated"
	InvalidStartup    Scenario = "invalid_startup"
	StartupTimeout    Scenario = "startup_timeout"
	InvalidOutput     Scenario = "invalid_output"
	Permission        Scenario = "permission"
	ExpiredPermission Scenario = "expired_permission"
	Cancellation      Scenario = "cancellation"
	SessionDeadline   Scenario = "session_deadline"
	Resume            Scenario = "resume"
	Signals           Scenario = "signals"
	OutputLimit       Scenario = "output_limit"
)

// SecretMarker is synthetic. Inject it into a diagnostic or other provider
// output in Ready to verify that normalization does not expose it.
const SecretMarker = "synthetic-contract-secret-do-not-emit"

// Fixture wires one fresh adapter to the fake peer. Assertions about the
// peer (e.g. allowlisted environment, argv, process cleanup) can use Verify,
// which runs after the session is closed. Ref builds any persisted reference
// required by the adapter; nil uses the normalized request and terminal event.
type Fixture struct {
	Worker           workers.Worker
	Request          workers.StartRequest
	Ref              func(workers.Event) workers.SessionReference
	Verify           func(*testing.T)
	ExpectedFeatures map[workers.Feature]workers.Support
	CleanupUncertain bool
	// AssertDeadline, if set, checks that the session_deadline terminal error
	// was caused by the deadline rather than another cancellation.
	AssertDeadline func(*testing.T, *workers.Error)
	// ExpireDeadline, if set, fires the session deadline on demand. The
	// session_deadline scenario then calls it once the session has started and
	// needs no real-time race.
	ExpireDeadline func()
}

// Factory prepares a deterministic peer for the scenario, using t.Cleanup
// to release fixture resources. No scenario may use real network or credentials.
//
// Ready succeeds and uses tri-state capabilities (mark an engine-unverified
// optional feature unknown). InvalidStartup and StartupTimeout fail before Start
// returns; InvalidOutput reaches a typed terminal after startup. Permission requests a required
// operation with a stable ID and waits; ExpiredPermission requests it with a
// near-term expiry. Cancellation keeps a session busy until stopped.
// SessionDeadline keeps it busy past a configured session timeout. Resume
// supports exact restoration or reports it unsupported. Signals reports
// zero input, absent output, provider units and quota exhaustion; adapters
// without verified signals must still exercise quota error mapping if the
// fake peer can report it. OutputLimit produces output beyond a small budget.
type Factory func(*testing.T, Scenario) Fixture

// Run exercises the worker boundary. Adapter-specific process and protocol
// assertions belong in the supplied fixture (or in separate adapter tests).
func Run(t *testing.T, newFixture Factory) {
	t.Helper()
	tests := []struct {
		scenario Scenario
		run      func(*testing.T, context.Context, Fixture)
	}{
		{Ready, ready},
		{MissingCLI, startupError(workers.ErrProviderUnavailable)},
		{WrongVersion, startupError(workers.ErrProviderUnavailable, workers.ErrTransportUnavailable)},
		{Unauthenticated, startupError(workers.ErrAuthenticationRequired, workers.ErrAuthenticationRejected)},
		{InvalidStartup, startupError(workers.ErrOutputProtocolInvalid)},
		{StartupTimeout, startupError(workers.ErrStartupTimeout)},
		{InvalidOutput, terminalError(workers.ErrOutputProtocolInvalid)},
		{Permission, permission(workers.PermissionAllow)},
		{Permission, permission(workers.PermissionDeny)},
		{ExpiredPermission, expiredPermission},
		{Cancellation, cancellation},
		{SessionDeadline, sessionDeadline},
		{Resume, resume},
		{Signals, signals},
		{OutputLimit, terminalError(workers.ErrSessionFailed, workers.ErrOutputProtocolInvalid)},
	}
	for _, tt := range tests {
		t.Run(string(tt.scenario), func(t *testing.T) {
			f := newFixture(t, tt.scenario)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if f.Verify != nil {
				t.Cleanup(func() { f.Verify(t) })
			}
			tt.run(t, ctx, f)
		})
	}
}

func capabilities(t *testing.T, ctx context.Context, f Fixture) workers.Capabilities {
	t.Helper()
	c, err := f.Worker.Capabilities(ctx)
	if err != nil {
		t.Fatalf("read capabilities: %v", err)
	}
	return c
}

func ready(t *testing.T, ctx context.Context, f Fixture) {
	c := capabilities(t, ctx, f)
	if c.Transports[f.Request.Transport] != workers.Supported || c.Authentication != workers.Supported {
		t.Fatal("ready peer must report verified transport and authentication")
	}
	for _, state := range c.Features {
		switch state {
		case workers.Unknown, workers.Unsupported, workers.Supported:
		default:
			t.Fatalf("invalid capability state: %q", state)
		}
	}
	for feature, want := range f.ExpectedFeatures {
		if got := c.Features[feature]; got != want {
			t.Errorf("feature %q: got %q, want %q", feature, got, want)
		}
	}
	s := start(t, ctx, f)
	events := drain(t, ctx, s, workers.EventSessionStarted, nil)
	if result := events[len(events)-1].Result; result.Outcome != workers.OutcomeSuccess || result.Error != nil {
		t.Fatalf("ready session did not succeed: %+v", result)
	}
}

func startupError(kinds ...workers.ErrorKind) func(*testing.T, context.Context, Fixture) {
	return func(t *testing.T, ctx context.Context, f Fixture) {
		s, err := f.Worker.Start(ctx, f.Request)
		assertStartupError(t, s, err, kinds...)
	}
}

// sessionDeadline needs the deadline to expire while the session runs. The
// adapters start the timer with the process, so under load a short deadline
// can expire during startup, which fails Start itself and never exercises a
// running session. Such an attempt is retried with a doubled budget, at most
// maxDeadlineAttempts times, each with its own context.
func sessionDeadline(t *testing.T, _ context.Context, f Fixture) {
	t.Helper()
	const maxDeadlineAttempts = 3
	req := f.Request
	if f.ExpireDeadline != nil {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		s, err := f.Worker.Start(ctx, req)
		if err != nil || s == nil {
			t.Fatalf("start session: %v", err)
		}
		checkClose(t, s)
		events := drain(t, ctx, s, workers.EventSessionStarted, func(e workers.Event) {
			if e.Kind == workers.EventSessionStarted {
				f.ExpireDeadline()
			}
		})
		result := events[len(events)-1].Result
		assertTerminalError(t, result, workers.ErrCancelled)
		var typed *workers.Error
		if f.AssertDeadline != nil && errors.As(result.Error, &typed) {
			f.AssertDeadline(t, typed)
		}
		return
	}
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		s, err := f.Worker.Start(ctx, req)
		if err == nil {
			checkClose(t, s)
			events := drain(t, ctx, s, workers.EventSessionStarted, nil)
			cancel()
			result := events[len(events)-1].Result
			assertTerminalError(t, result, workers.ErrCancelled)
			var typed *workers.Error
			if f.AssertDeadline != nil && errors.As(result.Error, &typed) {
				f.AssertDeadline(t, typed)
			}
			return
		}
		cancel()
		if !errors.Is(err, workers.ErrCancelled) || attempt == maxDeadlineAttempts {
			t.Fatalf("start session (attempt %d): %v", attempt, err)
		}
		if req.Limits.SessionTimeout > 0 {
			req.Limits.SessionTimeout *= 2
		}
		if !req.Limits.Deadline.IsZero() {
			req.Limits.Deadline = time.Now().Add(2 * time.Until(req.Limits.Deadline).Abs())
		}
		t.Logf("deadline expired during startup (%v); retrying with a longer one", err)
	}
}

func terminalError(kinds ...workers.ErrorKind) func(*testing.T, context.Context, Fixture) {
	return func(t *testing.T, ctx context.Context, f Fixture) {
		s := start(t, ctx, f)
		events := drain(t, ctx, s, workers.EventSessionStarted, nil)
		assertTerminalError(t, events[len(events)-1].Result, kinds...)
	}
}

func expectKind(t *testing.T, err error, kinds ...workers.ErrorKind) {
	t.Helper()
	for _, k := range kinds {
		if errors.Is(err, k) && !strings.Contains(fmt.Sprint(err), SecretMarker) {
			return
		}
	}
	t.Fatalf("expected a safe error of kind %v; got %T", kinds, err)
}

func assertStartupError(t *testing.T, s workers.Session, err error, kinds ...workers.ErrorKind) {
	t.Helper()
	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
		t.Fatal("failed startup or resume returned a session")
	}
	expectKind(t, err, kinds...)
}

func assertTerminalError(t *testing.T, result *workers.SessionResult, kinds ...workers.ErrorKind) {
	t.Helper()
	if result.Outcome == workers.OutcomeSuccess || result.Error == nil {
		t.Fatalf("expected unsuccessful terminal with error of kind %v", kinds)
	}
	expectKind(t, result.Error, kinds...)
}

func start(t *testing.T, ctx context.Context, f Fixture) workers.Session {
	t.Helper()
	s, err := f.Worker.Start(ctx, f.Request)
	if err != nil || s == nil {
		t.Fatalf("start session: %v", err)
	}
	checkClose(t, s)
	return s
}

func checkClose(t *testing.T, s workers.Session) {
	t.Helper()
	t.Cleanup(func() {
		for i := 0; i < 2; i++ {
			if err := s.Close(); err != nil {
				t.Errorf("close session: %v", err)
			}
		}
	})
}

func drain(t *testing.T, ctx context.Context, s workers.Session, first workers.EventKind, onEvent func(workers.Event)) []workers.Event {
	t.Helper()
	var events []workers.Event
	for {
		select {
		case <-ctx.Done():
			t.Fatal("event stream did not terminate")
		case event, ok := <-s.Events():
			if !ok {
				if len(events) < 2 || events[len(events)-1].Kind != workers.EventSessionFinished {
					t.Fatal("event stream closed without a terminal event")
				}
				return events
			}
			if event.SessionID == "" || event.SessionID != s.ID() || event.Sequence == 0 || event.Timestamp.IsZero() {
				t.Fatal("invalid event envelope")
			}
			if len(events) == 0 && event.Kind != first {
				t.Fatalf("expected first event %q, got %q", first, event.Kind)
			}
			if len(events) > 0 {
				last := events[len(events)-1]
				if last.Sequence >= event.Sequence || last.Kind == workers.EventSessionFinished {
					t.Fatal("events were reordered or followed a terminal event")
				}
			}
			if event.Kind == workers.EventSessionFinished && event.Result == nil {
				t.Fatal("terminal result was absent")
			}
			wire, err := json.Marshal(event)
			if err != nil || len(wire) > workers.MaxEventBytes || strings.Contains(string(wire), SecretMarker) {
				t.Fatal("event is oversized, unserializable, or contains the synthetic secret")
			}
			events = append(events, event)
			if onEvent != nil {
				onEvent(event)
			}
		}
	}
}
