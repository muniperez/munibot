package copilot

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

// TestSmoke runs the installed Copilot CLI against a disposable account.
// MUNIBOT_COPILOT_PATH must be the absolute path of the pinned binary (it
// defaults to `copilot` on PATH). It makes one short model request and uses
// quota. The operator is the account verifier here: only run it signed in.
func TestSmoke(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to run against the real Copilot CLI")
	}
	exe := os.Getenv("MUNIBOT_COPILOT_PATH")
	if exe == "" {
		var err error
		if exe, err = exec.LookPath("copilot"); err != nil {
			t.Skip("copilot not found")
		}
	}
	dir := t.TempDir()
	home := os.Getenv("MUNIBOT_COPILOT_ACCOUNT_HOME")
	if home == "" {
		t.Skip("set MUNIBOT_COPILOT_ACCOUNT_HOME to a signed-in isolated account home")
	}
	w, err := New(Config{
		Executable: exe, CredentialRef: testRef, ProbeDir: dir, Home: home,
		VerifyAccount: signedIn, SessionIDKey: []byte("synthetic-session-id-key-32-bytes!"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	caps, err := w.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities() error = %v", err)
	}
	t.Logf("runtime=%+v acp=%s resume=%s", caps.Runtime, caps.Transports[workers.ACP], caps.Features[workers.FeatureResume])
	s, err := w.Start(ctx, workers.StartRequest{
		Provider: workers.ProviderCopilot, Transport: workers.ACP, WorkspaceID: "smoke", TaskID: "smoke",
		AttemptID: "smoke", WorkingDir: dir, Prompt: "Reply with the single word: pong. Do not use any tools.",
		CredentialRef: testRef, Policy: workers.PolicyContext{Role: workers.RoleDelegated, ApprovalMode: workers.ApprovalNone},
	})
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer s.Close()
	var last workers.Event
	var reply strings.Builder
	for ev := range s.Events() {
		t.Logf("event %s", ev.Kind)
		if ev.Kind == workers.EventAssistantMessage {
			reply.WriteString(ev.Text)
		}
		last = ev
	}
	if last.Kind != workers.EventSessionFinished || last.Result == nil || last.Result.Outcome != workers.OutcomeSuccess {
		t.Fatalf("terminal event = %s result = %+v", last.Kind, last.Result)
	}
	if !strings.Contains(strings.ToLower(reply.String()), "pong") {
		t.Fatalf("reply %q does not contain the expected text", reply.String())
	}
}
