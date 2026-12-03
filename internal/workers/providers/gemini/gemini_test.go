package gemini_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// providerHome is a synthetic, repository-owned isolated HOME fixture.
func providerHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.Abs("testdata/provider-home")
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func config(t *testing.T, peer *acptest.Peer) gemini.Config {
	return gemini.Config{
		Executable:        executable,
		Verification:      verified,
		CredentialRef:     credential,
		ProviderHome:      providerHome(t),
		AuthCheck:         signedIn,
		ProbeDir:          wd(t),
		Launcher:          peer,
		SessionIDKey:      []byte("synthetic-session-id-key-32-bytes!"),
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

// withoutPins drops the empty NAME= assignments that keep Gemini from
// loading credentials from a checkout's .env, after checking they are there.
func withoutPins(t *testing.T, args []string) []string {
	t.Helper()
	var out []string
	pins := 0
	for _, a := range args {
		if name, value, ok := strings.Cut(a, "="); ok && value == "" && name != "" && !strings.ContainsAny(name, " ;") {
			pins++
			continue
		}
		out = append(out, a)
	}
	if pins == 0 {
		t.Errorf("launch pins no credential variables: %q", args)
	}
	return out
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
			if l.Executable != "/usr/bin/env" || !slices.Equal(withoutPins(t, l.Args), []string{"HOME=" + providerHome(t), "NO_BROWSER=true", executable, "--approval-mode", "default", "--acp"}) {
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
			opts.Turn = throttled("QUOTA_EXHAUSTED")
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
				workers.FeaturePermissionRequests: workers.Unknown,
				workers.FeaturePermissionPause:    workers.Unknown,
				workers.FeatureCancellation:       workers.Supported,
				workers.FeatureResume:             workers.Supported,
				workers.FeatureToolControls:       workers.Unknown,
			},
		}
	})
}

// writeLogin creates home/.gemini with the given files.
func writeLogin(t *testing.T, home string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	oauthSettings = `{"security":{"auth":{"selectedType":"oauth-personal"}}}`
	signedInCreds = `{"refresh_token":"synthetic-refresh"}`
)

func TestSignedOutLoginCreatesNoSession(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = nil
	c.VerifySignIn = true
	c.LoginHome = t.TempDir()
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Authentication != workers.Unsupported {
		t.Fatalf("authentication = %v, want unsupported", caps.Authentication)
	}
	if l, s := len(peer.Launches()), peer.Sessions(); l != 1 || s != 0 {
		t.Fatalf("%d launches and %d sessions, want 1 and 0", l, s)
	}
}

// TestSignInRunsOnTheSessionConnection: the sign-in check uses the launch's
// own ACP connection, and Start reuses the session it created, so no second
// process is started (or killed: in a sandbox, a kill stops the container).
func TestSignInRunsOnTheSessionConnection(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts acptest.Options
		want workers.ErrorKind
	}{
		{"signed in", acptest.Options{AgentVersion: version}, ""},
		{"signed out", acptest.Options{AgentVersion: version, NewSessionError: acpsdk.NewAuthRequired(nil)}, workers.ErrAuthenticationRejected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer := acptest.New(tt.opts)
			c := config(t, peer)
			c.AuthCheck = nil
			c.VerifySignIn = true
			c.LoginHome = t.TempDir()
			writeLogin(t, c.LoginHome, map[string]string{"settings.json": oauthSettings, "oauth_creds.json": signedInCreds})
			w, err := gemini.New(c)
			if err != nil {
				t.Fatal(err)
			}
			s, err := w.Start(t.Context(), request(t))
			if tt.want != "" {
				if !errors.Is(err, tt.want) {
					t.Fatalf("Start error = %v, want %s", err, tt.want)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				for range s.Events() {
				}
				_ = s.Close()
				if n := peer.Sessions(); n != 1 {
					t.Fatalf("%d sessions, want the sign-in session reused", n)
				}
			}
			if n := len(peer.Launches()); n != 1 {
				t.Fatalf("%d launches, want 1", n)
			}
			verifyLaunches(peer)(t)
		})
	}
}

func TestGoogleLoginWithoutTokenIsNotLaunched(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = nil
	c.VerifySignIn = true
	c.LoginHome = t.TempDir()
	dir := filepath.Join(c.LoginHome, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"security":{"auth":{"selectedType":"oauth-personal"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Capabilities(t.Context())
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrAuthenticationRequired {
		t.Fatalf("capabilities error = %v, want authentication_required", err)
	}
	// Gemini would run its interactive sign-in on the ACP stream.
	if n := len(peer.Launches()); n != 0 {
		t.Fatalf("%d launches, want 0", n)
	}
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

// throttled returns a turn that fails with JSON-RPC 429. A non-empty reason is
// sent as the error data's reason field.
func throttled(reason string) acptest.TurnFunc {
	return func(*acptest.Turn) (acpsdk.PromptResponse, error) {
		var data any
		if reason != "" {
			data = map[string]string{"reason": reason}
		}
		return acpsdk.PromptResponse{}, acpsdk.NewRequestError(429, "throttled "+contracttest.SecretMarker, data)
	}
}

func terminalResult(s workers.Session) *workers.SessionResult {
	var last *workers.SessionResult
	for e := range s.Events() {
		if e.Result != nil {
			last = e.Result
		}
	}
	return last
}

func TestThrottledTurnMapsToContractKind(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   workers.ErrorKind
	}{
		{name: "rate limit", want: workers.ErrRateLimited},
		{name: "quota", reason: "QUOTA_EXHAUSTED", want: workers.ErrQuotaExhausted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer := acptest.New(acptest.Options{AgentVersion: version, Turn: throttled(tt.reason)})
			w, err := gemini.New(config(t, peer))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, err := w.Start(ctx, request(t))
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			result := terminalResult(s)
			if result == nil || result.Error == nil || result.Error.Kind != tt.want {
				t.Fatalf("terminal result = %+v, want kind %s", result, tt.want)
			}
			if strings.Contains(result.Error.Diagnostic, contracttest.SecretMarker) {
				t.Error("throttling diagnostic leaked provider text")
			}
		})
	}
}

func TestNewRequiresDedicatedProviderHome(t *testing.T) {
	home := providerHome(t)
	tests := map[string]string{
		"relative":  "testdata/provider-home",
		"missing":   filepath.Join(home, "absent"),
		"not a dir": filepath.Join(home, ".keep"),
	}
	for name, path := range tests {
		t.Run(name, func(t *testing.T) {
			c := config(t, nil)
			c.Launcher = nil
			c.ProviderHome = path
			_, err := gemini.New(c)
			var typed *workers.Error
			if !errors.As(err, &typed) || typed.Kind != workers.ErrConfigurationInvalid {
				t.Fatalf("New error = %v, want %s", err, workers.ErrConfigurationInvalid)
			}
		})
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

func TestSessionModelIsPassedToCLI(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.Models = []workers.ModelCapability{{ID: "gemini-2.5-pro"}}
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	req := request(t)
	req.Model = "gemini-2.5-pro"
	s, err := w.Start(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	var started bool
	for _, l := range peer.Launches() {
		if slices.Equal(withoutPins(t, l.Args), []string{"HOME=" + providerHome(t), "NO_BROWSER=true", executable, "--approval-mode", "default", "--acp", "--model", "gemini-2.5-pro"}) {
			started = true
		}
	}
	if !started {
		t.Fatalf("no session launch with --model: %+v", peer.Launches())
	}

	req.Model = "gemini-other"
	if _, err := w.Start(t.Context(), req); err == nil {
		t.Fatal("unconfigured model started")
	}
	c.Models = []workers.ModelCapability{{ID: "--yolo"}}
	if _, err := gemini.New(c); err == nil {
		t.Fatal("flag-like model accepted")
	}
}

// seedCapture records the first stdin write of each launch (the seeded
// login) and passes the rest to the fake ACP peer.
type seedCapture struct {
	peer  *acptest.Peer
	mu    sync.Mutex
	seeds [][]byte
}

func (c *seedCapture) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	p, err := c.peer.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &seedProcess{Process: p, c: c}, nil
}

type seedProcess struct {
	workers.Process
	c      *seedCapture
	seeded bool
}

func (p *seedProcess) Stdin() io.WriteCloser { return seedWriter{p} }

type seedWriter struct{ p *seedProcess }

func (w seedWriter) Write(b []byte) (int, error) {
	if !w.p.seeded {
		w.p.seeded = true
		w.p.c.mu.Lock()
		w.p.c.seeds = append(w.p.c.seeds, slices.Clone(b))
		w.p.c.mu.Unlock()
		return len(b), nil
	}
	return w.p.Process.Stdin().Write(b)
}

func (w seedWriter) Close() error { return w.p.Process.Stdin().Close() }

// TestSandboxHomeIsSeededFromStoredLogin: in a sandbox HOME is the writable
// tmpfs home, and each launch seeds it through stdin with the login the
// daemon read from LoginHome, before running the pinned CLI.
func TestSandboxHomeIsSeededFromStoredLogin(t *testing.T) {
	const home = "/home/worker"
	peer := acptest.New(acptest.Options{AgentVersion: version})
	capture := &seedCapture{peer: peer}
	c := config(t, peer)
	c.Launcher = capture
	c.ProviderHome, c.LoginHome, c.SeedLogin = home, t.TempDir(), true
	writeLogin(t, c.LoginHome, map[string]string{"settings.json": oauthSettings, "oauth_creds.json": signedInCreds})
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.Start(t.Context(), request(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	launches := peer.Launches()
	if len(launches) == 0 {
		t.Fatal("no launch")
	}
	for _, l := range launches {
		args := withoutPins(t, l.Args)
		if len(args) != 10 || l.Executable != "/usr/bin/env" ||
			!slices.Equal(args[:4], []string{"HOME=" + home, "NO_BROWSER=true", "/bin/sh", "-c"}) ||
			!slices.Equal(args[5:], []string{"gemini-seed", executable, "--approval-mode", "default", "--acp"}) {
			t.Errorf("unexpected launch: %+v", l)
		}
		if strings.Contains(strings.Join(l.Args, " "), "synthetic-refresh") {
			t.Error("login appeared in launch arguments")
		}
	}
	want := fmt.Sprintf("%d\n%s0\n%d\n%s", len(signedInCreds), signedInCreds, len(oauthSettings), oauthSettings)
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.seeds) != len(launches) || string(capture.seeds[0]) != want {
		t.Fatalf("seeds = %q", capture.seeds)
	}
	c.LoginHome = ""
	if _, err := gemini.New(c); err == nil {
		t.Fatal("seeding without a login home was accepted")
	}
}

// TestCachedSignInDoesNotCoverNewCredentials: a positive result is cached
// for the credentials one launch was given. Switching the account from
// Google to an API key must validate the key, not reuse the cached result.
func TestCachedSignInDoesNotCoverNewCredentials(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "synthetic-revoked-key")
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = nil
	c.VerifySignIn = true
	c.LoginHome = t.TempDir()
	checks := 0
	c.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		checks++
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	})}
	writeLogin(t, c.LoginHome, map[string]string{"settings.json": oauthSettings, "oauth_creds.json": signedInCreds})
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if caps, err := w.Capabilities(t.Context()); err != nil || caps.Authentication != workers.Supported {
			t.Fatalf("oauth: %v, %v", caps.Authentication, err)
		}
	}
	if n := peer.Sessions(); n != 1 {
		t.Fatalf("%d sign-in sessions, want 1 (second result cached)", n)
	}
	writeLogin(t, c.LoginHome, map[string]string{"settings.json": `{"security":{"auth":{"selectedType":"gemini-api-key"}}}`})
	if caps, err := w.Capabilities(t.Context()); err != nil || caps.Authentication != workers.Unsupported {
		t.Fatalf("revoked key: %v, %v", caps.Authentication, err)
	}
	if checks != 1 {
		t.Fatalf("%d key checks, want 1", checks)
	}
}

// TestSignInWithoutLoginSourceFailsClosed: with no configured login (a
// sandbox without a credential mount), Gemini could sign in with whatever
// it finds, such as a key in the checkout's .env, so the account is
// reported signed out without asking the CLI.
func TestSignInWithoutLoginSourceFailsClosed(t *testing.T) {
	peer := acptest.New(acptest.Options{AgentVersion: version})
	c := config(t, peer)
	c.AuthCheck = nil
	c.VerifySignIn = true
	w, err := gemini.New(c)
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(t.Context())
	if err != nil || caps.Authentication != workers.Unsupported {
		t.Fatalf("authentication = %v, %v; want unsupported", caps.Authentication, err)
	}
	if n := peer.Sessions(); n != 0 {
		t.Fatalf("%d sessions, want 0", n)
	}
	if _, err := w.Start(t.Context(), request(t)); err == nil {
		t.Fatal("session started without a login source")
	}
	for _, l := range peer.Launches() {
		for _, name := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_GEMINI_BASE_URL"} {
			if !slices.Contains(l.Args, name+"=") {
				t.Errorf("launch does not pin %s: %q", name, l.Args)
			}
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
