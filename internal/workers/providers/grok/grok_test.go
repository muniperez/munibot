package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const testCredential workers.CredentialRef = "test-account"

func TestCapabilitiesRequirePositiveAuthenticationAndStayUnverified(t *testing.T) {
	tests := []struct {
		name     string
		probe    string
		wantErr  workers.ErrorKind
		wantAuth workers.Support
	}{
		{name: "authenticated", probe: `{"version":"1.2.3","authenticated":true}`, wantAuth: workers.Supported},
		{name: "unauthenticated", probe: `{"version":"1.2.3","authenticated":false}`, wantErr: workers.ErrAuthenticationRequired},
		{name: "missing authentication state", probe: `{"version":"1.2.3"}`, wantErr: workers.ErrAuthenticationRequired},
		{name: "malformed response", probe: `not json`, wantErr: workers.ErrAuthenticationRequired},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker := newTestWorker(t, &fakeLauncher{probeOutput: tt.probe})
			caps, err := worker.Capabilities(context.Background())
			if tt.wantErr != "" {
				var got *workers.Error
				if !errors.As(err, &got) || got.Kind != tt.wantErr {
					t.Fatalf("Capabilities() error = %v, want %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Capabilities() error = %v", err)
			}
			if caps.Authentication != tt.wantAuth {
				t.Fatalf("authentication = %q, want %q", caps.Authentication, tt.wantAuth)
			}
			if !caps.Verification.At.IsZero() || caps.Verification.TestedRange != "" {
				t.Fatalf("unverified provider has verification metadata: %+v", caps.Verification)
			}
			if caps.Transports[Transport] != workers.Supported {
				t.Fatalf("transport %q not reported", Transport)
			}
			registry, err := workers.NewRegistry(workers.Registration{Transport: Transport, Worker: worker})
			if err != nil {
				t.Fatal(err)
			}
			_, err = registry.Select(context.Background(), workers.SelectionRequest{
				Provider: workers.ProviderGrok, Headless: Transport, CredentialRef: testCredential,
			})
			var got *workers.Error
			if !errors.As(err, &got) || got.Kind != workers.ErrTransportUnavailable {
				t.Fatalf("Registry.Select() error = %v, want unverified transport", err)
			}
		})
	}
}

func TestStartKeepsPromptOutOfArgsAndMapsStreamingJSON(t *testing.T) {
	launcher := &fakeLauncher{
		probeOutput: `{"version":"1.2.3","authenticated":true}`,
		sessionOutput: strings.Join([]string{
			`{"type":"thought","data":"private reasoning"}`,
			`{"type":"text","data":"fixture response"}`,
			`{"type":"tool_call","toolCallId":"call_1","title":"Read","toolName":"read_file","status":"in_progress"}`,
			`{"type":"tool_call_update","toolCallId":"call_1","status":"completed"}`,
			`{"type":"usage","messageId":"resp_1","stopReason":"end_turn","usage":{"input_tokens":812,"output_tokens":45}}`,
			`{"type":"future_record","anything":true}`,
			`{"type":"end","stopReason":"end_turn","sessionId":"fixture-session"}`,
			"",
		}, "\n"),
	}
	worker := newTestWorker(t, launcher)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const prompt = "synthetic prompt"
	session, err := worker.Start(context.Background(), workers.StartRequest{
		Provider: workers.ProviderGrok, Transport: Transport, WorkspaceID: "workspace",
		TaskID: "task", AttemptID: "attempt", WorkingDir: dir, Prompt: prompt,
		AcceptanceCriteria: []string{"synthetic acceptance condition"},
		CredentialRef:      testCredential, EnvAllowlist: []string{},
		Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var kinds []workers.EventKind
	var texts, tools []string
	var usageOut *int64
	for ev := range session.Events() {
		kinds = append(kinds, ev.Kind)
		switch ev.Kind {
		case workers.EventAssistantMessage:
			texts = append(texts, ev.Text)
		case workers.EventToolActivity:
			tools = append(tools, ev.Tool.Name+":"+ev.Tool.Summary)
		case workers.EventUsage:
			usageOut = ev.Usage.Output
		}
	}
	if len(kinds) < 3 || kinds[0] != workers.EventSessionStarted || kinds[len(kinds)-1] != workers.EventSessionFinished {
		t.Fatalf("unexpected event sequence: %v", kinds)
	}
	if strings.Join(texts, "|") != "fixture response" {
		t.Fatalf("assistant text = %q, want only the response (thoughts dropped)", texts)
	}
	if strings.Join(tools, "|") != "read_file:Read" {
		t.Fatalf("tool activity = %q", tools)
	}
	if usageOut == nil || *usageOut != 45 {
		t.Fatalf("usage output = %v, want 45", usageOut)
	}

	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	if len(launcher.requests) != 2 {
		t.Fatalf("launched %d processes, want probe and session", len(launcher.requests))
	}
	if got := strings.Join(launcher.requests[0].Args, " "); got != "auth status --json" {
		t.Fatalf("probe args = %q", got)
	}
	joined := strings.Join(launcher.requests[1].Args, " ")
	for _, want := range []string{"--prompt-file /dev/stdin", "--output-format streaming-json", "--permission-mode default"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("session args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, prompt) || strings.Contains(joined, "acceptance condition") {
		t.Fatalf("task content leaked into process arguments: %q", joined)
	}
	if got := launcher.stdin[1].String(); !strings.Contains(got, prompt) || !strings.Contains(got, "synthetic acceptance condition") {
		t.Fatalf("stdin missing prompt or criteria: %q", got)
	}
}

func TestStreamLineOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		outcome workers.Outcome
		kind    workers.ErrorKind
	}{
		{name: "end turn", line: `{"type":"end","stopReason":"end_turn"}`, outcome: workers.OutcomeSuccess},
		{name: "turn limit", line: `{"type":"end","stopReason":"max_turn_requests"}`, outcome: workers.OutcomeIncomplete},
		{name: "cancelled", line: `{"type":"end","stopReason":"cancelled"}`, outcome: workers.OutcomeIncomplete},
		{name: "refusal fails closed", line: `{"type":"end","stopReason":"refusal"}`, outcome: workers.OutcomeFailed},
		{name: "unknown reason fails closed", line: `{"type":"end","stopReason":"something_new"}`, outcome: workers.OutcomeFailed},
		{name: "rate limited error", line: `{"type":"error","message":"429 Too Many Requests"}`, outcome: workers.OutcomeFailed, kind: workers.ErrRateLimited},
		{name: "login required error", line: `{"type":"error","message":"please log in"}`, outcome: workers.OutcomeFailed, kind: workers.ErrAuthenticationRequired},
		{name: "unclassified error", line: `{"type":"error","message":"secret-bearing text"}`, outcome: workers.OutcomeFailed, kind: workers.ErrSessionFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			items, err := mapStreamLine(json.RawMessage(tt.line))
			if err != nil || len(items) != 1 || items[0].Finish == nil {
				t.Fatalf("mapStreamLine() = %+v, %v; want one finish item", items, err)
			}
			if items[0].Finish.Outcome != tt.outcome {
				t.Fatalf("outcome = %q, want %q", items[0].Finish.Outcome, tt.outcome)
			}
			if tt.kind != "" && (items[0].Finish.Error == nil || items[0].Finish.Error.Kind != tt.kind) {
				t.Fatalf("error = %+v, want kind %s", items[0].Finish.Error, tt.kind)
			}
			if items[0].Finish.Error != nil && strings.Contains(items[0].Finish.Error.Diagnostic, "secret-bearing") {
				t.Fatal("provider error text leaked into the typed error")
			}
		})
	}
}

func TestBuildCommandRejectsResumeAndEmptyPrompt(t *testing.T) {
	if _, err := buildCommand(headlessRequest("  ")); err == nil {
		t.Fatal("empty prompt accepted")
	}
	req := headlessRequest("prompt")
	req.Resume = &workers.SessionReference{}
	_, err := buildCommand(req)
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrResumeUnsupported {
		t.Fatalf("buildCommand(resume) error = %v, want resume unsupported", err)
	}
}

func TestBuildCommandNeverRequestsAllowAllApproval(t *testing.T) {
	cmd, err := buildCommand(headlessRequest("prompt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range cmd.Args {
		switch arg {
		case "--yolo", "--always-approve", "--dangerously-skip-permissions", "--allow", "bypassPermissions":
			t.Fatalf("command requests allow-all approval via %q: %v", arg, cmd.Args)
		}
		if strings.HasPrefix(arg, "--allow") || strings.HasPrefix(arg, "--dangerously") {
			t.Fatalf("command requests allow-all approval via %q: %v", arg, cmd.Args)
		}
	}
}

func TestNewRequiresPinnedVersion(t *testing.T) {
	_, err := New(Config{Executable: "/synthetic/grok", CredentialRef: testCredential})
	var got *workers.Error
	if !errors.As(err, &got) || got.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New() error = %v, want configuration invalid", err)
	}
}

const testVersion = "1.2.3"

func newTestWorker(t *testing.T, launcher workers.Launcher) workers.Worker {
	t.Helper()
	worker, err := New(Config{
		Executable: "/synthetic/grok", CLIVersion: testVersion,
		CredentialRef: testCredential, Launcher: launcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func headlessRequest(prompt string) headless.CommandRequest {
	return headless.CommandRequest{StartRequest: workers.StartRequest{Prompt: prompt}}
}

type fakeLauncher struct {
	mu            sync.Mutex
	probeOutput   string
	sessionOutput string
	requests      []workers.LaunchRequest
	stdin         []*captureStdin
}

func (l *fakeLauncher) Start(_ context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, req)
	stdout := l.sessionOutput
	if strings.Contains(strings.Join(req.Args, " "), "auth status") {
		stdout = l.probeOutput
	}
	input := &captureStdin{}
	l.stdin = append(l.stdin, input)
	return &fakeProcess{
		stdin:  input,
		stdout: io.NopCloser(bytes.NewReader([]byte(stdout))),
		stderr: io.NopCloser(bytes.NewReader(nil)),
	}, nil
}

type captureStdin struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *captureStdin) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *captureStdin) Close() error { return nil }

func (w *captureStdin) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type fakeProcess struct {
	stdin  *captureStdin
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func (p *fakeProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *fakeProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *fakeProcess) Kill() error           { return nil }
func (p *fakeProcess) Wait() error           { return nil }
