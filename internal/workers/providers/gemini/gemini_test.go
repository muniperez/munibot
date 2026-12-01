package gemini_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
	"github.com/muniperez/munibot/internal/workers/contracttest"
	"github.com/muniperez/munibot/internal/workers/providers/gemini"
)

const (
	executable = "/opt/fake/bin/gemini"
	version    = "1.0.0"
	credential = workers.CredentialRef("gemini-account-ref")
	// quotaCode is a synthetic JSON-RPC code used to exercise the
	// ClassifyError passthrough, not a verified Gemini code.
	quotaCode = -32029
)

var secretInput = json.RawMessage(`{"token":"` + contracttest.SecretMarker + `"}`)

var verified = acp.Verification{
	CLIVersions: []string{version},
	TestedRange: "1.0.x",
	At:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
}

func wd(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func signedIn(context.Context, workers.CredentialRef) (workers.Support, error) {
	return workers.Supported, nil
}

func config(t *testing.T, peer *acptest.Peer) gemini.Config {
	return gemini.Config{
		Executable:    executable,
		Verification:  verified,
		CredentialRef: credential,
		AuthCheck:     signedIn,
		ProbeDir:      wd(t),
		Launcher:      peer,
		SessionIDKey:  []byte("synthetic-session-id-key-32-bytes!"),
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
		Provider: workers.ProviderGemini, Transport: gemini.Transport, WorkspaceID: "workspace", TaskID: "task",
		AttemptID: "attempt", WorkingDir: wd(t), Prompt: "fix the bug", CredentialRef: credential,
		EnvAllowlist: []string{"PATH"}, Policy: workers.PolicyContext{Role: workers.RoleDelegated},
	}
}

// verifyLaunches checks the fake peer saw only the ACP launch shape and that
// no process survived the scenario.
func verifyLaunches(peer *acptest.Peer) func(*testing.T) {
	return func(t *testing.T) {
		deadline := time.Now().Add(2 * time.Second)
		for peer.Live() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if n := peer.Live(); n != 0 {
			t.Errorf("%d fake Gemini processes still running", n)
		}
		for _, l := range peer.Launches() {
			wire, _ := json.Marshal(l)
			if strings.Contains(string(wire), contracttest.SecretMarker) {
				t.Error("launch request contains the synthetic secret")
			}
			if l.Executable != executable || len(l.Args) != 1 || l.Args[0] != "--acp" {
				t.Errorf("unexpected launch: %+v", l)
			}
		}
	}
}

func TestContract(t *testing.T) {
	contracttest.Run(t, func(t *testing.T, scenario contracttest.Scenario) contracttest.Fixture {
		opts := acptest.Options{AgentVersion: version, Resume: true, Stderr: contracttest.SecretMarker}
		req := request(t)
		cfg := func(*gemini.Config) {}
		switch scenario {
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
			cfg = func(c *gemini.Config) { c.StartupTimeout = 50 * time.Millisecond }
		case contracttest.Permission:
			opts.Turn = permissionTurn
		case contracttest.ExpiredPermission:
			opts.Turn = permissionTurn
			cfg = func(c *gemini.Config) { c.PermissionTimeout = 50 * time.Millisecond }
		case contracttest.Cancellation:
			opts.Turn = waitTurn
		case contracttest.SessionDeadline:
			opts.Turn = waitTurn
			req.Limits.SessionTimeout = 50 * time.Millisecond
		case contracttest.Signals:
			opts.Turn = func(*acptest.Turn) (acpsdk.PromptResponse, error) {
				return acpsdk.PromptResponse{}, acpsdk.NewRequestError(quotaCode, contracttest.SecretMarker, contracttest.SecretMarker)
			}
		case contracttest.InvalidOutput:
			opts.Turn = func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
				t.WriteRaw("{not json " + contracttest.SecretMarker)
				return waitTurn(t)
			}
		case contracttest.OutputLimit:
			req.Limits.MaxOutputBytes = 20
			opts.Turn = func(t *acptest.Turn) (acpsdk.PromptResponse, error) {
				if err := t.Text(strings.Repeat("output exceeds the budget ", 4)); err != nil {
					return acpsdk.PromptResponse{}, err
				}
				return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
			}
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
		}
		peer := acptest.New(opts)
		c := config(t, peer)
		cfg(&c)
		w, err := gemini.New(c)
		if err != nil {
			t.Fatal(err)
		}
		return contracttest.Fixture{
			Worker: w, Request: req, Verify: verifyLaunches(peer), CleanupUncertain: true,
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

func TestUnknownSignInFailsClosed(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = nil
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Authentication == workers.Supported {
		t.Fatal("sign-in must not be reported Supported without a positive check")
	}
	_, err = w.Start(t.Context(), request(t))
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrAuthenticationRequired {
		t.Fatalf("Start error = %v, want %s", err, workers.ErrAuthenticationRequired)
	}
}

func TestSignInCheckErrorIsProviderUnavailable(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = func(context.Context, workers.CredentialRef) (workers.Support, error) {
		return workers.Unknown, errors.New("check refused")
	}
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Capabilities(t.Context())
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrProviderUnavailable {
		t.Fatalf("Capabilities error = %v, want %s", err, workers.ErrProviderUnavailable)
	}
}

func TestNewRequiresPinnedVersion(t *testing.T) {
	_, err := gemini.New(gemini.Config{Executable: executable, CredentialRef: credential})
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrConfigurationInvalid {
		t.Fatalf("New error = %v, want %s", err, workers.ErrConfigurationInvalid)
	}
}

func waitTurn(t *acptest.Turn) (acpsdk.PromptResponse, error) {
	<-t.Ctx.Done()
	return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonCancelled}, nil
}

func permissionTurn(t *acptest.Turn) (acpsdk.PromptResponse, error) {
	r, err := t.RequestPermission(acpsdk.ToolCallUpdate{
		ToolCallId: "call-1",
		Title:      acpsdk.PatchSet("edit file"),
		Kind:       acpsdk.PatchSet(acpsdk.ToolKindEdit),
	})
	if err != nil {
		return acpsdk.PromptResponse{}, err
	}
	if acptest.Selected(r) == "allow-once" {
		return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
	}
	return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonCancelled}, nil
}
