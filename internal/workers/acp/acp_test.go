package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
	"github.com/muniperez/munibot/internal/workers/contracttest"
)

const (
	provider   workers.ProviderID    = "fake-acp"
	credential workers.CredentialRef = "account-ref"
	quotaCode                        = -32029
)

var secretInput = json.RawMessage(`{"token":"` + contracttest.SecretMarker + `"}`)

func secretTool() acpsdk.ToolCallUpdate {
	return acpsdk.ToolCallUpdate{
		ToolCallId: "call-1",
		Title:      acpsdk.PatchSet("edit file"),
		Kind:       acpsdk.PatchSet(acpsdk.ToolKindEdit),
		RawInput:   acpsdk.PatchSet(secretInput),
		Locations:  acpsdk.PatchSet([]acpsdk.ToolCallLocation{{Path: "main.go"}}),
	}
}

func waitTurn(t *acptest.Turn) (acpsdk.PromptResponse, error) {
	<-t.Ctx.Done()
	return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonCancelled}, nil
}

func permissionTurn(t *acptest.Turn) (acpsdk.PromptResponse, error) {
	r, err := t.RequestPermission(secretTool())
	if err != nil {
		return acpsdk.PromptResponse{}, err
	}
	if acptest.Selected(r) == "allow-once" {
		if err := t.Text("applied"); err != nil {
			return acpsdk.PromptResponse{}, err
		}
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}
	return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonCancelled}, nil
}

func wd(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func config(t *testing.T, peer *acptest.Peer) acp.Config {
	return acp.Config{
		Provider:      provider,
		CredentialRef: credential,
		Executable:    "/opt/fake/bin/fake-acp",
		Args:          []string{"--acp"},
		EnvAllowlist:  []string{"HOME"},
		ProbeDir:      wd(t),
		Launcher:      peer,
		Verification:  acp.Verification{CLIVersions: []string{"1.0.0"}, TestedRange: "1.0.x", At: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
		Probe: func(_ context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
			return acp.ProbeResult{CLIVersion: in.Initialize.AgentVersion, Authentication: workers.Supported, CredentialRef: in.CredentialRef}, nil
		},
		SessionIDKey: []byte("synthetic-session-id-key-32-bytes!"),
		Models:       []workers.ModelCapability{{ID: "test-model", Authoritative: true}},
		ClassifyError: func(e *acpsdk.RequestError) (workers.ErrorKind, bool) {
			if e.Code == quotaCode {
				return workers.ErrQuotaExhausted, true
			}
			return "", false
		},
		StartupTimeout:    2 * time.Second,
		CancelGrace:       200 * time.Millisecond,
		PermissionTimeout: 2 * time.Second,
		Logger:            slog.New(slog.DiscardHandler),
	}
}

func request(t *testing.T) workers.StartRequest {
	return workers.StartRequest{
		Provider: provider, Transport: workers.ACP, Model: "test-model", WorkspaceID: "workspace", TaskID: "task",
		AttemptID: "attempt", WorkingDir: wd(t), Prompt: "fix the bug", CredentialRef: credential,
		EnvAllowlist: []string{"PATH"}, Policy: workers.PolicyContext{Role: workers.RoleDelegated},
	}
}

func verify(peer *acptest.Peer) func(*testing.T) {
	return func(t *testing.T) {
		deadline := time.Now().Add(2 * time.Second)
		for peer.Live() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if n := peer.Live(); n != 0 {
			t.Errorf("%d fake ACP processes still running", n)
		}
		for _, l := range peer.Launches() {
			wire, _ := json.Marshal(l)
			if strings.Contains(string(wire), contracttest.SecretMarker) {
				t.Error("launch request contains the synthetic secret")
			}
			if l.Executable != "/opt/fake/bin/fake-acp" || len(l.Args) == 0 || l.Args[0] != "--acp" {
				t.Errorf("unexpected launch: %+v", l)
			}
		}
	}
}

func TestContract(t *testing.T) {
	contracttest.Run(t, func(t *testing.T, scenario contracttest.Scenario) contracttest.Fixture {
		opts := acptest.Options{Resume: true, Stderr: contracttest.SecretMarker}
		req := request(t)
		var tune func(*acp.Config)
		switch scenario {
		case contracttest.Ready:
			opts.Turn = func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
				if err := t.Update(acpsdk.SessionUpdate{ToolCall: &acpsdk.SessionUpdateToolCall{
					ToolCallId: "call-1", Title: "edit file", Kind: acpsdk.ToolKindEdit, RawInput: secretInput,
					Status: acpsdk.ToolCallStatusCompleted,
				}}); err != nil {
					return acpsdk.PromptResponse{}, err
				}
				if err := t.Text("done"); err != nil {
					return acpsdk.PromptResponse{}, err
				}
				return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
			}
		case contracttest.MissingCLI:
			opts.Missing = true
		case contracttest.WrongVersion:
			opts.AgentVersion = "0.9.0"
		case contracttest.Unauthenticated:
			opts.NewSessionError = acpsdk.NewAuthRequired(map[string]string{"hint": contracttest.SecretMarker})
		case contracttest.InvalidStartup:
			opts.InitializeGarbage = true
		case contracttest.StartupTimeout:
			opts.InitializeHang = true
			tune = func(c *acp.Config) { c.StartupTimeout = 50 * time.Millisecond }
		case contracttest.InvalidOutput:
			opts.Turn = func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
				t.WriteRaw("{not json " + contracttest.SecretMarker)
				return waitTurn(t)
			}
		case contracttest.Permission:
			opts.Turn = permissionTurn
		case contracttest.ExpiredPermission:
			opts.Turn = permissionTurn
			tune = func(c *acp.Config) { c.PermissionTimeout = 50 * time.Millisecond }
		case contracttest.Cancellation:
			opts.Turn = waitTurn
		case contracttest.SessionDeadline:
			opts.Turn = waitTurn
			req.Limits.SessionTimeout = 50 * time.Millisecond
		case contracttest.Signals:
			opts.Turn = func(*acptest.Turn) (acpsdk.PromptResponse, error) {
				return acpsdk.PromptResponse{}, acpsdk.NewRequestError(quotaCode, contracttest.SecretMarker, contracttest.SecretMarker)
			}
		case contracttest.OutputLimit:
			req.Limits.MaxOutputBytes = 20
			opts.Turn = func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
				if err := t.Text(strings.Repeat("output exceeds the budget ", 4)); err != nil {
					return acpsdk.PromptResponse{}, err
				}
				return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
			}
		}
		peer := acptest.New(opts)
		cfg := config(t, peer)
		if tune != nil {
			tune(&cfg)
		}
		w, err := acp.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return contracttest.Fixture{
			Worker: w, Request: req, Verify: verify(peer), CleanupUncertain: true,
			ExpectedFeatures: map[workers.Feature]workers.Support{
				workers.FeatureStreaming:          workers.Supported,
				workers.FeaturePermissionRequests: workers.Supported,
				workers.FeaturePermissionPause:    workers.Supported,
				workers.FeatureCancellation:       workers.Supported,
				workers.FeatureResume:             workers.Supported,
				workers.FeatureToolControls:       workers.Unknown,
			},
		}
	})
}

func run(t *testing.T, peer *acptest.Peer, tune func(*acp.Config), onEvent func(workers.Session, workers.Event)) []workers.Event {
	t.Helper()
	cfg := config(t, peer)
	if tune != nil {
		tune(&cfg)
	}
	w, err := acp.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := w.Start(ctx, request(t))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = s.Close() }()
	var events []workers.Event
	for {
		select {
		case <-ctx.Done():
			t.Fatal("session did not finish")
		case e, ok := <-s.Events():
			if !ok {
				return events
			}
			events = append(events, e)
			if onEvent != nil {
				onEvent(s, e)
			}
		}
	}
}

func terminal(t *testing.T, events []workers.Event) *workers.SessionResult {
	t.Helper()
	if len(events) == 0 || events[len(events)-1].Result == nil {
		t.Fatal("missing terminal event")
	}
	return events[len(events)-1].Result
}

func TestAllowNeverSelectsAllowAlways(t *testing.T) {
	var got acpsdk.PermissionOptionId
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		r, err := t.RequestPermission(secretTool(),
			acpsdk.PermissionOption{OptionId: "always", Name: "Always", Kind: acpsdk.PermissionOptionKindAllowAlways},
			acpsdk.PermissionOption{OptionId: "reject", Name: "Reject", Kind: acpsdk.PermissionOptionKindRejectOnce})
		if err != nil {
			return acpsdk.PromptResponse{}, err
		}
		got = acptest.Selected(r)
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}})
	events := run(t, peer, nil, func(s workers.Session, e workers.Event) {
		if e.Kind == workers.EventPermissionRequested {
			if err := s.RespondPermission(t.Context(), e.Permission.ID, workers.PermissionAllow); err != nil {
				t.Errorf("respond: %v", err)
			}
		}
	})
	if got == "always" {
		t.Fatal("adapter granted a persistent allow_always permission")
	}
	if r := terminal(t, events); !errors.Is(r.Error, workers.ErrPermissionDenied) {
		t.Fatalf("terminal = %+v, want permission denied", r)
	}
}

func TestEventsAreNormalizedAndRedacted(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		for _, u := range []acpsdk.SessionUpdate{
			acpsdk.UpdateAgentThoughtText("thinking\x1b[31m"),
			acpsdk.UpdateAgentMessageText("hello secret-value"),
			{Plan: &acpsdk.SessionUpdatePlan{Entries: []acpsdk.PlanEntry{
				{Content: "a", Priority: acpsdk.PlanEntryPriorityHigh, Status: acpsdk.PlanEntryStatusCompleted},
				{Content: "b", Priority: acpsdk.PlanEntryPriorityLow, Status: acpsdk.PlanEntryStatusPending},
			}}},
		} {
			if err := t.Update(u); err != nil {
				return acpsdk.PromptResponse{}, err
			}
		}
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn, Usage: &acpsdk.Usage{InputTokens: 3, OutputTokens: 7, TotalTokens: 10}}, nil
	}})
	events := run(t, peer, func(c *acp.Config) {
		c.Redact = func(s string) string { return strings.ReplaceAll(s, "secret-value", "[redacted]") }
	}, nil)
	var kinds []workers.EventKind
	var texts []string
	var usage *workers.Usage
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.Text != "" {
			texts = append(texts, e.Text)
		}
		if e.Usage != nil {
			usage = e.Usage
		}
	}
	joined := strings.Join(texts, "|")
	if strings.Contains(joined, "secret-value") || strings.Contains(joined, "\x1b") {
		t.Fatalf("unsanitized text: %q", joined)
	}
	if !strings.Contains(joined, "hello [redacted]") || !strings.Contains(joined, "1 of 2") {
		t.Fatalf("missing normalized text: %q", joined)
	}
	if usage == nil || usage.Input == nil || *usage.Input != 3 || usage.Output == nil || *usage.Output != 7 || usage.Source != workers.SourceProvider {
		t.Fatalf("usage = %+v", usage)
	}
	if r := terminal(t, events); r.Outcome != workers.OutcomeSuccess {
		t.Fatalf("terminal = %+v (kinds %v)", r, kinds)
	}
}

func TestLoadSessionReplayIsSuppressed(t *testing.T) {
	peer := acptest.New(acptest.Options{Load: true, Replay: "replayed history"})
	cfg := config(t, peer)
	w, err := acp.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	caps, err := w.Capabilities(ctx)
	if err != nil || caps.Features[workers.FeatureResume] != workers.Supported {
		t.Fatalf("caps = %+v, %v", caps.Features, err)
	}
	req := request(t)
	s, err := w.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var last workers.Event
	for e := range s.Events() {
		last = e
	}
	_ = s.Close()

	r := workers.ResumeRequest{StartRequest: req}
	r.AttemptID = "attempt-2"
	r.Reference = workers.SessionReference{
		ID: last.SessionID, LastSequence: last.Sequence, Provider: provider, Transport: workers.ACP, Model: req.Model,
		WorkspaceID: req.WorkspaceID, WorkingDir: req.WorkingDir, TaskID: req.TaskID, AttemptID: req.AttemptID,
		CLIVersion: caps.Runtime.CLIVersion, CredentialRef: credential,
	}
	resumed, err := w.Resume(ctx, r)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer func() { _ = resumed.Close() }()
	for e := range resumed.Events() {
		if strings.Contains(e.Text, "replayed") {
			t.Fatal("session/load replay leaked into the resumed stream")
		}
		if e.Sequence <= last.Sequence {
			t.Fatal("resumed sequence regressed")
		}
	}
}

func TestOversizedLineIsProtocolViolation(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		t.WriteRaw(`{"jsonrpc":"2.0","method":"x","params":"` + strings.Repeat("a", 4096) + `"}`)
		return waitTurn(t)
	}})
	events := run(t, peer, func(c *acp.Config) { c.MaxMessageBytes = 1024 }, nil)
	if r := terminal(t, events); !errors.Is(r.Error, workers.ErrOutputProtocolInvalid) {
		t.Fatalf("terminal = %+v", r)
	}
	if peer.Live() != 0 {
		t.Fatal("process left running after protocol violation")
	}
}

func TestRequestArgsAndEnvAreForwarded(t *testing.T) {
	peer := acptest.New(acptest.Options{})
	run(t, peer, func(c *acp.Config) {
		c.RequestArgs = func(r workers.StartRequest) ([]string, error) { return []string{"--model", r.Model}, nil }
	}, nil)
	var found bool
	for _, l := range peer.Launches() {
		if strings.Join(l.Args, " ") == "--acp --model test-model" {
			found = true
			if strings.Join(l.EnvAllowlist, ",") != "HOME,PATH" {
				t.Errorf("env allowlist = %v", l.EnvAllowlist)
			}
		}
	}
	if !found {
		t.Fatalf("launches = %+v", peer.Launches())
	}
}

func TestSDKVersionMatchesModule(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Skip("build info unavailable")
	}
	for _, dep := range info.Deps {
		if dep.Path == "github.com/coder/acp-go-sdk" {
			if dep.Version != acp.SDKVersion {
				t.Fatalf("SDKVersion = %s, module = %s", acp.SDKVersion, dep.Version)
			}
			return
		}
	}
	t.Skip("acp-go-sdk not listed in build info")
}

func newWorker(t *testing.T, peer *acptest.Peer, tune func(*acp.Config)) *acp.Worker {
	t.Helper()
	cfg := config(t, peer)
	if tune != nil {
		tune(&cfg)
	}
	w, err := acp.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func drainAll(t *testing.T, ctx context.Context, s workers.Session) []workers.Event {
	t.Helper()
	var events []workers.Event
	for {
		select {
		case <-ctx.Done():
			t.Fatal("event stream did not close")
		case e, ok := <-s.Events():
			if !ok {
				return events
			}
			events = append(events, e)
		}
	}
}

func TestCancelEndsTurnWhenDescendantHoldsOutput(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	peer := acptest.New(acptest.Options{HoldOutput: true, Turn: func(*acptest.Turn) (acpsdk.PromptResponse, error) {
		<-block // ignores session/cancel and the kill
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}})
	w := newWorker(t, peer, func(c *acp.Config) { c.CancelGrace = 50 * time.Millisecond })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := w.Start(ctx, request(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	began := time.Now()
	if err := s.Cancel(ctx, workers.CancelRequested); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if time.Since(began) > 2*time.Second {
		t.Fatal("cancel was not bounded")
	}
	if r := terminal(t, drainAll(t, ctx, s)); !errors.Is(r.Error, workers.ErrCancelled) {
		t.Fatalf("terminal = %+v", r)
	}
}

func TestUnreapedProcessReportsCleanupUncertain(t *testing.T) {
	peer := acptest.New(acptest.Options{HoldOutput: true, NeverExits: true})
	t.Cleanup(peer.Release)
	events := run(t, peer, func(c *acp.Config) {
		c.CancelGrace = 20 * time.Millisecond
		c.TeardownTimeout = 50 * time.Millisecond
	}, nil)
	if r := terminal(t, events); !r.CleanupUncertain {
		t.Fatalf("terminal = %+v, want cleanup uncertain", r)
	}
}

func TestCancelWithoutDrainingDoesNotDeadlock(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		for i := 0; i < 100 && t.Ctx.Err() == nil; i++ {
			_ = t.Text("chunk")
		}
		return waitTurn(t)
	}})
	w := newWorker(t, peer, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := w.Start(ctx, request(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for len(s.Events()) < cap(s.Events())-1 {
		time.Sleep(time.Millisecond)
	}
	if err := s.Cancel(ctx, workers.CancelRequested); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if r := terminal(t, drainAll(t, ctx, s)); !errors.Is(r.Error, workers.ErrCancelled) {
		t.Fatalf("terminal = %+v", r)
	}
}

func TestPermissionExpiresWhileUndelivered(t *testing.T) {
	var got acpsdk.PermissionOptionId = "unset"
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		for i := 0; i < 2*eventCap; i++ {
			_ = t.Text("chunk")
		}
		r, err := t.RequestPermission(secretTool())
		if err != nil {
			return acpsdk.PromptResponse{}, err
		}
		got = acptest.Selected(r)
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}})
	w := newWorker(t, peer, func(c *acp.Config) { c.PermissionTimeout = 50 * time.Millisecond })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := w.Start(ctx, request(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	time.Sleep(200 * time.Millisecond) // the consumer is not reading
	events := drainAll(t, ctx, s)
	if r := terminal(t, events); !errors.Is(r.Error, workers.ErrPermissionDenied) {
		t.Fatalf("terminal = %+v", r)
	}
	if got == "allow-once" || got == "allow-always" {
		t.Fatalf("expired permission was granted: %q", got)
	}
}

const eventCap = 16

func TestEndTurnWithUnresolvedPermissionFails(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		detached := *t
		detached.Ctx = context.Background()
		go func() { _, _ = detached.RequestPermission(secretTool()) }()
		time.Sleep(50 * time.Millisecond)
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}})
	events := run(t, peer, nil, nil)
	if r := terminal(t, events); r.Outcome == workers.OutcomeSuccess || !errors.Is(r.Error, workers.ErrSessionFailed) {
		t.Fatalf("terminal = %+v", r)
	}
}

func TestFinalUsageCountsTowardOutputLimit(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(*acptest.Turn) (acpsdk.PromptResponse, error) {
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn, Usage: &acpsdk.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}}, nil
	}})
	w := newWorker(t, peer, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := request(t)
	req.Limits.MaxOutputBytes = 50
	s, err := w.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if r := terminal(t, drainAll(t, ctx, s)); !errors.Is(r.Error, workers.ErrSessionFailed) {
		t.Fatalf("terminal = %+v", r)
	}
}

func TestStartReusesProbeSession(t *testing.T) {
	peer := acptest.New(acptest.Options{})
	events := run(t, peer, func(c *acp.Config) {
		c.Probe = func(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
			for range 2 {
				if err := in.NewSession(ctx); err != nil {
					return acp.ProbeResult{}, err
				}
			}
			return acp.ProbeResult{CLIVersion: in.Initialize.AgentVersion, Authentication: workers.Supported, CredentialRef: in.CredentialRef}, nil
		}
	}, nil)
	if n := peer.Sessions(); n != 1 {
		t.Fatalf("%d sessions created, want the probe's session reused", n)
	}
	if len(peer.Launches()) != 1 || len(events) == 0 || events[len(events)-1].Kind != workers.EventSessionFinished {
		t.Fatalf("launches = %d, events = %+v", len(peer.Launches()), events)
	}
}

func TestStartRequiresConfirmedAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		result acp.ProbeResult
		want   workers.ErrorKind
		auth   workers.Support
	}{
		"unknown":       {acp.ProbeResult{CLIVersion: "1.0.0", Authentication: workers.Unknown, CredentialRef: credential}, workers.ErrAuthenticationRequired, workers.Unknown},
		"unconfirmed":   {acp.ProbeResult{CLIVersion: "1.0.0", Authentication: workers.Supported}, workers.ErrAuthenticationRejected, workers.Unsupported},
		"other account": {acp.ProbeResult{CLIVersion: "1.0.0", Authentication: workers.Supported, CredentialRef: "other"}, workers.ErrAuthenticationRejected, workers.Unsupported},
		"wrong version": {acp.ProbeResult{CLIVersion: "2.0.0", Authentication: workers.Supported, CredentialRef: credential}, workers.ErrTransportUnavailable, workers.Supported},
	} {
		t.Run(name, func(t *testing.T) {
			peer := acptest.New(acptest.Options{})
			w := newWorker(t, peer, func(c *acp.Config) {
				c.Probe = func(context.Context, acp.ProbeInput) (acp.ProbeResult, error) { return tc.result, nil }
			})
			caps, err := w.Capabilities(t.Context())
			if err != nil || caps.Authentication != tc.auth {
				t.Fatalf("capabilities authentication = %q, %v", caps.Authentication, err)
			}
			s, err := w.Start(t.Context(), request(t))
			if s != nil || !errors.Is(err, tc.want) {
				t.Fatalf("start = %v, %v; want %s", s, err, tc.want)
			}
		})
	}
	if _, err := acp.New(acp.Config{Provider: provider, Executable: "/opt/fake/bin/fake-acp", ProbeDir: wd(t)}); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("config without a probe was accepted: %v", err)
	}
}

func TestNullResumeResultIsRejected(t *testing.T) {
	var broken atomic.Bool
	peer := acptest.New(acptest.Options{Resume: true, RewriteOutput: func(line string) string {
		if broken.Load() {
			return strings.Replace(line, `"result":{}`, `"result":null`, 1)
		}
		return line
	}})
	w := newWorker(t, peer, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	caps, err := w.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := request(t)
	s, err := w.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	events := drainAll(t, ctx, s)
	_ = s.Close()
	end := events[len(events)-1]

	broken.Store(true)
	r := workers.ResumeRequest{StartRequest: req}
	r.AttemptID = "attempt-2"
	r.Reference = workers.SessionReference{
		ID: end.SessionID, LastSequence: end.Sequence, Provider: provider, Transport: workers.ACP, Model: req.Model,
		WorkspaceID: req.WorkspaceID, WorkingDir: req.WorkingDir, TaskID: req.TaskID, AttemptID: req.AttemptID,
		CLIVersion: caps.Runtime.CLIVersion, CredentialRef: credential,
	}
	resumed, err := w.Resume(ctx, r)
	if resumed != nil {
		_ = resumed.Close()
	}
	if resumed != nil || !errors.Is(err, workers.ErrOutputProtocolInvalid) {
		t.Fatalf("resume = %v, %v; want output_protocol_invalid", resumed, err)
	}
}

func TestSessionIDsAreOpaque(t *testing.T) {
	peer := acptest.New(acptest.Options{Turn: func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
		if err := t.Update(acpsdk.SessionUpdate{ToolCall: &acpsdk.SessionUpdateToolCall{
			ToolCallId: "native-call-id", Title: "edit", Kind: acpsdk.ToolKindEdit, Status: acpsdk.ToolCallStatusCompleted,
		}}); err != nil {
			return acpsdk.PromptResponse{}, err
		}
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}})
	for _, e := range run(t, peer, nil, nil) {
		wire, _ := json.Marshal(e)
		if strings.Contains(string(wire), "fake-session") || strings.Contains(string(wire), "native-call-id") {
			t.Fatalf("native ID leaked: %s", wire)
		}
	}

	unsealed := newWorker(t, acptest.New(acptest.Options{Resume: true}), func(c *acp.Config) { c.SessionIDKey = nil })
	caps, err := unsealed.Capabilities(t.Context())
	if err != nil || caps.Features[workers.FeatureResume] != workers.Unsupported {
		t.Fatalf("resume without a session ID key = %q, %v", caps.Features[workers.FeatureResume], err)
	}
	if _, err := unsealed.Resume(t.Context(), workers.ResumeRequest{StartRequest: request(t)}); !errors.Is(err, workers.ErrResumeUnsupported) {
		t.Fatalf("resume = %v", err)
	}
	if _, err := acp.New(func() acp.Config {
		c := config(t, peer)
		c.SessionIDKey = []byte("short")
		return c
	}()); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("short key accepted: %v", err)
	}
}

func TestAuthErrorsInvalidateAuthCache(t *testing.T) {
	cache := acp.NewAuthCache(0, nil)
	cache.Remember("acct", "1.0.0", cache.Begin("acct"))
	peer := acptest.New(acptest.Options{})
	w := newWorker(t, peer, func(c *acp.Config) {
		c.AuthCache, c.AuthAccount = cache, "acct"
		c.Probe = func(context.Context, acp.ProbeInput) (acp.ProbeResult, error) {
			return acp.ProbeResult{}, &workers.Error{Kind: workers.ErrAuthenticationRequired, Diagnostic: "typed"}
		}
	})
	if _, err := w.Start(t.Context(), request(t)); !errors.Is(err, workers.ErrAuthenticationRequired) {
		t.Fatalf("start = %v", err)
	}
	if cache.Fresh("acct", "1.0.0") {
		t.Fatal("typed authentication error left the cache warm")
	}
}

func TestFinalizeRunsBeforeTeardownOnlyAfterSuccess(t *testing.T) {
	for name, tc := range map[string]struct {
		stop     acpsdk.StopReason
		finalize error
		called   bool
		outcome  workers.Outcome
	}{
		"success":          {stop: acpsdk.StopReasonEndTurn, called: true, outcome: workers.OutcomeSuccess},
		"finalize failure": {stop: acpsdk.StopReasonEndTurn, finalize: errors.New("dirty"), called: true, outcome: workers.OutcomeFailed},
		"refusal":          {stop: acpsdk.StopReasonRefusal, outcome: workers.OutcomeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			peer := acptest.New(acptest.Options{Turn: func(*acptest.Turn) (acpsdk.PromptResponse, error) {
				return acpsdk.PromptResponse{StopReason: tc.stop}, nil
			}})
			w := newWorker(t, peer, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req := request(t)
			var called, live atomic.Bool
			req.Finalize = func(context.Context) error {
				called.Store(true)
				live.Store(peer.Live() > 0)
				return tc.finalize
			}
			s, err := w.Start(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			r := terminal(t, drainAll(t, ctx, s))
			if called.Load() != tc.called || (tc.called && !live.Load()) || r.Outcome != tc.outcome {
				t.Fatalf("called=%v live=%v result=%+v", called.Load(), live.Load(), r)
			}
		})
	}
}
