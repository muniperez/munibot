package contracttest

import (
	"context"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
)

func canMediate(c workers.Capabilities) bool {
	return c.Features[workers.FeaturePermissionRequests] == workers.Supported &&
		c.Features[workers.FeaturePermissionPause] == workers.Supported
}

func permission(decision workers.PermissionDecision) func(*testing.T, context.Context, Fixture) {
	return func(t *testing.T, ctx context.Context, f Fixture) {
		f.Request.Policy.RequirePermissionMediation = true
		if !canMediate(capabilities(t, ctx, f)) {
			s, err := f.Worker.Start(ctx, f.Request)
			assertStartupError(t, s, err, workers.ErrCapabilityUnsupported)
			return
		}
		s := start(t, ctx, f)
		expectKind(t, s.RespondPermission(ctx, "", workers.PermissionAllow), workers.ErrPermissionDenied)
		seen := false
		events := drain(t, ctx, s, workers.EventSessionStarted, func(e workers.Event) {
			if e.Kind != workers.EventPermissionRequested {
				return
			}
			seen = true
			if e.Permission == nil || e.Permission.ID == "" || !e.Permission.Required {
				t.Fatal("expected a required permission with a stable ID")
			}
			select {
			case <-s.Events():
				t.Fatal("session did not pause for the required permission")
			default:
			}
			expectKind(t, s.RespondPermission(ctx, e.Permission.ID+"-unknown", workers.PermissionAllow), workers.ErrPermissionDenied)
			if err := s.RespondPermission(ctx, e.Permission.ID, decision); err != nil {
				t.Fatalf("respond to permission: %v", err)
			}
			expectKind(t, s.RespondPermission(ctx, e.Permission.ID, decision), workers.ErrPermissionDenied)
		})
		if !seen {
			t.Fatal("required permission event was missing")
		}
		result := events[len(events)-1].Result
		if decision == workers.PermissionDeny {
			assertTerminalError(t, result, workers.ErrPermissionDenied)
		} else if result.Outcome != workers.OutcomeSuccess || result.Error != nil {
			t.Fatal("session did not succeed after allowing permission")
		}
	}
}

func expiredPermission(t *testing.T, ctx context.Context, f Fixture) {
	f.Request.Policy.RequirePermissionMediation = true
	if !canMediate(capabilities(t, ctx, f)) {
		s, err := f.Worker.Start(ctx, f.Request)
		assertStartupError(t, s, err, workers.ErrCapabilityUnsupported)
		return
	}
	s := start(t, ctx, f)
	var id string
	events := drain(t, ctx, s, workers.EventSessionStarted, func(e workers.Event) {
		if e.Kind == workers.EventPermissionRequested && e.Permission != nil {
			id = e.Permission.ID
			if e.Permission.ExpiresAt.IsZero() {
				t.Error("permission expiry was not surfaced")
			}
		}
	})
	if id == "" {
		t.Fatal("expiring permission request was not emitted")
	}
	assertTerminalError(t, events[len(events)-1].Result, workers.ErrPermissionDenied)
	expectKind(t, s.RespondPermission(ctx, id, workers.PermissionAllow), workers.ErrPermissionDenied)
}

func cancellation(t *testing.T, ctx context.Context, f Fixture) {
	for _, callerCancels := range []bool{false, true} {
		attemptCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if callerCancels {
			f.Request.AttemptID += "-caller-cancels"
		}
		s := start(t, attemptCtx, f)
		cancelled := make(chan error, 1)
		events := drain(t, ctx, s, workers.EventSessionStarted, func(e workers.Event) {
			if e.Kind == workers.EventSessionStarted {
				if callerCancels {
					cancel()
					cancelled <- nil
				} else {
					go func() { cancelled <- s.Cancel(ctx, workers.CancelRequested) }()
				}
			}
		})
		select {
		case err := <-cancelled:
			if err != nil {
				t.Fatalf("cancel session: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("cancel did not return")
		}
		if err := s.Cancel(ctx, workers.CancelRequested); err != nil {
			t.Fatalf("repeat cancellation: %v", err)
		}
		result := events[len(events)-1].Result
		assertTerminalError(t, result, workers.ErrCancelled)
		if result.CleanupUncertain != f.CleanupUncertain {
			t.Fatal("terminal result reported the wrong cleanup confidence")
		}
	}
}

func resume(t *testing.T, ctx context.Context, f Fixture) {
	c := capabilities(t, ctx, f)
	r := workers.ResumeRequest{StartRequest: f.Request}
	if c.Features[workers.FeatureResume] != workers.Supported {
		s, err := f.Worker.Resume(ctx, r)
		assertStartupError(t, s, err, workers.ErrResumeUnsupported)
		return
	}
	s := start(t, ctx, f)
	events := drain(t, ctx, s, workers.EventSessionStarted, nil)
	last := events[len(events)-1]
	if err := s.Close(); err != nil {
		t.Fatalf("close first attempt: %v", err)
	}

	r.AttemptID += "-resume"
	r.Reference = workers.SessionReference{
		ID: last.SessionID, LastSequence: last.Sequence, Provider: r.Provider, Transport: r.Transport,
		Model: r.Model, WorkspaceID: r.WorkspaceID, WorkingDir: r.WorkingDir, TaskID: r.TaskID,
		AttemptID: f.Request.AttemptID, CLIVersion: c.Runtime.CLIVersion,
		RepositoryRevision: r.RepositoryRevision, CredentialRef: r.CredentialRef,
	}
	if f.Ref != nil {
		r.Reference = f.Ref(last)
	}
	stale := r
	stale.Reference.ID += "-unknown-session"
	expired, err := f.Worker.Resume(ctx, stale)
	assertStartupError(t, expired, err, workers.ErrResumeExpired)

	continued, err := f.Worker.Resume(ctx, r)
	if err != nil || continued == nil {
		t.Fatalf("resume valid reference: %v", err)
	}
	checkClose(t, continued)
	events = drain(t, ctx, continued, workers.EventSessionResumed, nil)
	if continued.ID() != s.ID() || events[0].Sequence <= last.Sequence {
		t.Fatal("resume replaced the conversation or regressed its sequence")
	}
}

func signals(t *testing.T, ctx context.Context, f Fixture) {
	c := capabilities(t, ctx, f)
	s := start(t, ctx, f)
	var usage, quota bool
	events := drain(t, ctx, s, workers.EventSessionStarted, func(e workers.Event) {
		switch e.Kind {
		case workers.EventUsage:
			usage = true
			if v := e.Usage; v == nil || v.Input == nil || *v.Input != 0 || v.Output != nil ||
				v.Unit == "" || v.Source != workers.SourceProvider {
				t.Error("usage did not preserve absent vs zero, unit, or provenance")
			}
		case workers.EventQuota:
			quota = true
			if v := e.Limit; v == nil || v.Unit == "" || v.Source != workers.SourceProvider {
				t.Error("quota did not preserve unit or provenance")
			}
		}
	})
	if c.Features[workers.FeatureUsage] == workers.Supported && !usage {
		t.Error("verified usage signal was not emitted")
	}
	if c.Features[workers.FeatureQuota] == workers.Supported && !quota {
		t.Error("verified quota signal was not emitted")
	}
	assertTerminalError(t, events[len(events)-1].Result, workers.ErrQuotaExhausted)
}
