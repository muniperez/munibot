package muse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
)

func TestCapabilitiesRequirePositiveAuthenticationAndStayUnverified(t *testing.T) {
	tests := []struct {
		name     string
		probe    string
		wantErr  workers.ErrorKind
		wantAuth workers.Support
	}{
		{
			name:     "authenticated",
			probe:    `{"version":"1.2.3","authenticated":true}`,
			wantAuth: workers.Supported,
		},
		{
			name:    "unauthenticated",
			probe:   `{"version":"1.2.3","authenticated":false}`,
			wantErr: workers.ErrAuthenticationRequired,
		},
		{
			name:    "missing authentication state",
			probe:   `{"version":"1.2.3"}`,
			wantErr: workers.ErrAuthenticationRequired,
		},
		{
			name:    "malformed response",
			probe:   `not json`,
			wantErr: workers.ErrAuthenticationRequired,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			launcher := &fakeLauncher{probeOutput: tt.probe}
			worker := newTestWorker(t, launcher)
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
				Provider: workers.ProviderMuse, Headless: Transport, CredentialRef: testCredential,
			})
			var got *workers.Error
			if !errors.As(err, &got) || got.Kind != workers.ErrTransportUnavailable {
				t.Fatalf("Registry.Select() error = %v, want unverified transport", err)
			}
		})
	}
}

func TestStartKeepsPromptOutOfArgsAndUsesFakeJSONL(t *testing.T) {
	launcher := &fakeLauncher{
		probeOutput: `{"version":"1.2.3","authenticated":true}`,
		sessionOutput: strings.Join([]string{
			`{"type":"session","session_id":"fixture-session"}`,
			`{"type":"message","text":"fixture response"}`,
			`{"type":"result","outcome":"success"}`,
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
		Provider: workers.ProviderMuse, Transport: Transport, WorkspaceID: "workspace",
		TaskID: "task", AttemptID: "attempt", WorkingDir: dir, Prompt: prompt,
		AcceptanceCriteria: []string{"synthetic acceptance condition"},
		CredentialRef:      testCredential, EnvAllowlist: []string{"META_API_KEY"},
		Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var kinds []workers.EventKind
	for ev := range session.Events() {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == workers.EventAssistantMessage && ev.Text != "fixture response" {
			t.Fatalf("message = %q", ev.Text)
		}
	}
	if len(kinds) < 3 || kinds[0] != workers.EventSessionStarted || kinds[len(kinds)-1] != workers.EventSessionFinished {
		t.Fatalf("unexpected event sequence: %v", kinds)
	}

	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	if len(launcher.requests) != 2 {
		t.Fatalf("launched %d processes, want probe and session", len(launcher.requests))
	}
	probe := launcher.requests[0]
	if strings.Join(probe.Args, " ") != "auth status --json" {
		t.Fatalf("probe args = %q", probe.Args)
	}
	run := launcher.requests[1]
	joined := strings.Join(run.Args, " ")
	for _, want := range []string{"exec", "--json", "--disable-approval", "--prompt-file", "/dev/stdin"} {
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

const testCredential workers.CredentialRef = "test-account"

func newTestWorker(t *testing.T, launcher workers.Launcher) workers.Worker {
	t.Helper()
	worker, err := New(Config{
		Executable: "/synthetic/muse", CLIVersion: "1.2.3",
		CredentialRef: testCredential, Launcher: launcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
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
	var stdout string
	if strings.Contains(strings.Join(req.Args, " "), "auth status") {
		stdout = l.probeOutput
	} else {
		stdout = l.sessionOutput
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
	n, err := w.buf.Write(p)
	return n, err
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
