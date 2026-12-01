package opencode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
)

const (
	testCredential workers.CredentialRef = "fixture-opencode-profile"
	testModel                            = "fixture-provider/fixture-model"
	testVersion                          = "1.2.3"
)

func TestCapabilitiesProbesVersionAndAuthenticationWithFakes(t *testing.T) {
	auth, err := os.ReadFile("testdata/auth-list.txt")
	if err != nil {
		t.Fatal(err)
	}
	launcher := newCommandLauncher(t, string(auth))
	worker := newWorker(t, launcher, []string{testModel}, testVersion)

	caps, err := worker.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities() error = %v", err)
	}
	if caps.Authentication != workers.Supported || caps.CredentialRef != testCredential {
		t.Fatalf("authentication/account = %q/%q", caps.Authentication, caps.CredentialRef)
	}
	if caps.Transports[workers.ACP] != workers.Supported || caps.Verification.At.IsZero() {
		t.Fatalf("ACP verification missing: %+v", caps)
	}
	if len(caps.Models) != 1 || caps.Models[0].ID != testModel {
		t.Fatalf("configured models = %+v", caps.Models)
	}
	registry, err := workers.NewRegistry(workers.Registration{Transport: workers.ACP, Worker: worker})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Select(context.Background(), workers.SelectionRequest{
		Model: testModel, CredentialRef: testCredential,
	}); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("unmarked model selection error = %v, want explicit uncovered-model configuration", err)
	}
	selected, err := registry.Select(context.Background(), workers.SelectionRequest{
		Model: testModel, CredentialRef: testCredential,
		UncoveredModels: map[string]bool{testModel: true},
	})
	if err != nil {
		t.Fatalf("explicit uncovered-model selection failed: %v", err)
	}
	if selected.Provider != workers.ProviderOpenCode || selected.Model != testModel {
		t.Fatalf("selection = %+v, want explicit OpenCode model", selected)
	}

	got := launcher.recordedArgs()
	want := [][]string{
		{"acp"}, {"--version"}, {"auth", "list"},
		{"acp"}, {"--version"}, {"auth", "list"},
	}
	if len(got) != len(want) {
		t.Fatalf("launched args = %q, want %q", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("launch %d args = %q, want %q", i, got[i], want[i])
		}
	}
	for _, args := range got {
		if strings.Contains(strings.Join(args, " "), "synthetic-secret") {
			t.Fatalf("probe leaked credential material into args: %q", args)
		}
	}
}

func TestAuthenticationProbeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth string
	}{
		{name: "provider not authenticated", auth: "No authenticated integrations\n"},
		{name: "malformed response", auth: "not an auth list"},
		{name: "only another provider", auth: "Another Provider api\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := newCommandLauncher(t, tc.auth)
			worker := newWorker(t, launcher, []string{testModel}, testVersion)
			_, err := worker.Capabilities(context.Background())
			var typed *workers.Error
			if !errors.As(err, &typed) || typed.Kind != workers.ErrAuthenticationRequired {
				t.Fatalf("Capabilities() error = %v, want authentication_required", err)
			}
			if strings.Contains(err.Error(), "synthetic-secret") {
				t.Fatalf("error exposed auth response: %v", err)
			}
		})
	}
}

func TestUnverifiedVersionCannotBeSelected(t *testing.T) {
	launcher := newCommandLauncher(t, "Fixture Provider api\n")
	worker := newWorker(t, launcher, []string{testModel}, "different-version")

	caps, err := worker.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities() error = %v", err)
	}
	if caps.Transports[workers.ACP] != workers.Unknown {
		t.Fatalf("unverified version transport = %q, want unknown", caps.Transports[workers.ACP])
	}
	registry, err := workers.NewRegistry(workers.Registration{Transport: workers.ACP, Worker: worker})
	if err != nil {
		t.Fatal(err)
	}
	_, err = registry.Select(context.Background(), workers.SelectionRequest{
		Model: testModel, CredentialRef: testCredential,
		UncoveredModels: map[string]bool{testModel: true},
	})
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrTransportUnavailable {
		t.Fatalf("Registry.Select() error = %v, want transport_unavailable", err)
	}
}

func TestExplicitModelsAreRequiredAndValidated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		models []string
	}{
		{name: "empty"},
		{name: "missing provider", models: []string{"fixture-model"}},
		{name: "duplicate", models: []string{testModel, testModel}},
		{name: "whitespace", models: []string{"fixture-provider/model name"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(Config{
				Executable: "/synthetic/opencode", CredentialRef: testCredential, Models: tc.models,
			})
			var typed *workers.Error
			if !errors.As(err, &typed) || typed.Kind != workers.ErrConfigurationInvalid {
				t.Fatalf("New() error = %v, want configuration_invalid", err)
			}
		})
	}
}

func TestNewRequiresExplicitPerAccountDirectoriesAndEnvironment(t *testing.T) {
	setAccountEnvironment(t)
	base := Config{
		Executable: "/synthetic/opencode", CredentialRef: testCredential, Models: []string{testModel},
		HomeDir: testHomeDir, XDGDataHome: testDataDir, XDGConfigHome: testConfigDir,
	}
	if _, err := New(base); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("New() without environment allowlist error = %v, want configuration_invalid", err)
	}
	base.EnvAllowlist = []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"}
	if _, err := New(base); err != nil {
		t.Fatalf("New() with isolated account paths error = %v", err)
	}
	base.XDGConfigHome = base.XDGDataHome
	t.Setenv("XDG_CONFIG_HOME", base.XDGDataHome)
	if _, err := New(base); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("New() with reused data/config path error = %v, want configuration_invalid", err)
	}
}

func TestConfigureModelRequiresPositiveACPConfirmation(t *testing.T) {
	conn := &modelConfigFake{
		response: acpsdk.SetSessionConfigOptionResponse{ConfigOptions: []acpsdk.SessionConfigOption{{
			Select: &acpsdk.SessionConfigOptionSelect{
				Id: "model", CurrentValue: acpsdk.SessionConfigValueId(testModel),
			},
		}}},
	}
	if err := configureModel(context.Background(), conn, "fixture-session", testModel); err != nil {
		t.Fatalf("configureModel() error = %v", err)
	}
	if conn.request.ValueId == nil || conn.request.ValueId.ConfigId != "model" ||
		conn.request.ValueId.Value != acpsdk.SessionConfigValueId(testModel) {
		t.Fatalf("ACP model request = %+v", conn.request)
	}

	conn.response.ConfigOptions[0].Select.CurrentValue = "different/model"
	err := configureModel(context.Background(), conn, "fixture-session", testModel)
	var typed *workers.Error
	if !errors.As(err, &typed) || typed.Kind != workers.ErrCapabilityUnsupported {
		t.Fatalf("model mismatch error = %v, want capability_unsupported", err)
	}
}

func TestMalformedAndOversizedVersionResponsesFailSafely(t *testing.T) {
	for _, output := range []string{"", "1.2.3\nother", strings.Repeat("x", 129)} {
		if _, ok := parseVersion([]byte(output)); ok {
			t.Fatalf("parseVersion(%q) unexpectedly succeeded", output)
		}
	}
	if got, ok := parseVersion([]byte(" 1.2.3 \n")); !ok || got != "1.2.3" {
		t.Fatalf("parseVersion() = %q, %t", got, ok)
	}
}

func TestAuthParserOnlyAcceptsStructuredProviderIdentifiers(t *testing.T) {
	auth, err := os.ReadFile("testdata/auth-list.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !hasConfiguredProviderAuth(auth, []string{"fixture-provider"}) {
		t.Fatal("did not find provider in the plain-text auth-list fixture")
	}
	if hasConfiguredProviderAuth([]byte("Fixture Provider unknown\n"), []string{"fixture-provider"}) {
		t.Fatal("accepted an unrecognized credential type")
	}
	if hasConfiguredProviderAuth([]byte(`{"provider":"fixture-provider"}`), []string{"fixture-provider"}) {
		t.Fatal("accepted JSON instead of the plain-text auth-list format")
	}
	if !hasConfiguredProviderAuth([]byte("\x1b[90mFixture Provider\x1b[0m \x1b[90mapi\x1b[0m\n"), []string{"fixture-provider"}) {
		t.Fatal("did not parse ANSI-styled CLI output")
	}
}

func TestSmokeOpenCode(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to probe an installed OpenCode CLI")
	}
	executable := os.Getenv("MUNIBOT_OPENCODE_EXECUTABLE")
	model := os.Getenv("MUNIBOT_OPENCODE_MODEL")
	credentialRef := workers.CredentialRef(os.Getenv("MUNIBOT_OPENCODE_CREDENTIAL_REF"))
	version := os.Getenv("MUNIBOT_OPENCODE_VERSION")
	testedRange := os.Getenv("MUNIBOT_OPENCODE_TESTED_RANGE")
	verifiedAt, err := time.Parse(time.RFC3339, os.Getenv("MUNIBOT_OPENCODE_VERIFIED_AT"))
	homeDir := os.Getenv("MUNIBOT_OPENCODE_HOME")
	dataHome := os.Getenv("MUNIBOT_OPENCODE_XDG_DATA_HOME")
	configHome := os.Getenv("MUNIBOT_OPENCODE_XDG_CONFIG_HOME")
	if executable == "" || model == "" || credentialRef == "" || version == "" || testedRange == "" ||
		homeDir == "" || dataHome == "" || configHome == "" || err != nil {
		t.Fatal("smoke requires executable, model, credential ref, version, tested range, RFC3339 verification date, and account-isolated HOME/XDG directories")
	}
	env := []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"}
	for _, name := range strings.Split(os.Getenv("MUNIBOT_OPENCODE_ENV_ALLOWLIST"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			env = append(env, name)
		}
	}
	worker, err := New(Config{
		Executable: executable, CredentialRef: credentialRef, Models: []string{model}, EnvAllowlist: env,
		HomeDir: homeDir, XDGDataHome: dataHome, XDGConfigHome: configHome,
		Verification: acp.Verification{CLIVersions: []string{version}, TestedRange: testedRange, At: verifiedAt},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	caps, err := worker.Capabilities(ctx)
	if err != nil {
		t.Fatalf("OpenCode smoke probe failed: %v", err)
	}
	if caps.Runtime.CLIVersion != version || caps.Authentication != workers.Supported ||
		caps.Transports[workers.ACP] != workers.Supported {
		t.Fatalf("unexpected OpenCode smoke capabilities: version=%q auth=%q ACP=%q",
			caps.Runtime.CLIVersion, caps.Authentication, caps.Transports[workers.ACP])
	}
	t.Logf("OpenCode CLI version %s passed version/auth/ACP initialization probe; broader compatibility verification remains required", version)
}

func newWorker(t *testing.T, launcher *commandLauncher, models []string, verifiedVersion string) *acp.Worker {
	t.Helper()
	setAccountEnvironment(t)
	worker, err := New(Config{
		Executable: "/synthetic/opencode", CredentialRef: testCredential,
		Launcher: launcher, Models: models, EnvAllowlist: []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"},
		HomeDir: testHomeDir, XDGDataHome: testDataDir, XDGConfigHome: testConfigDir,
		Verification: acp.Verification{
			CLIVersions: []string{verifiedVersion}, TestedRange: verifiedVersion,
			At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

const (
	testHomeDir   = "/fixture/opencode/account/home"
	testDataDir   = "/fixture/opencode/account/data"
	testConfigDir = "/fixture/opencode/account/config"
)

func setAccountEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", testHomeDir)
	t.Setenv("XDG_DATA_HOME", testDataDir)
	t.Setenv("XDG_CONFIG_HOME", testConfigDir)
}

type modelConfigFake struct {
	request  acpsdk.SetSessionConfigOptionRequest
	response acpsdk.SetSessionConfigOptionResponse
	err      error
}

func (f *modelConfigFake) SetSessionConfigOption(_ context.Context, req acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error) {
	f.request = req
	return f.response, f.err
}

type commandLauncher struct {
	t    *testing.T
	peer *acptest.Peer
	auth string
	mu   sync.Mutex
	args [][]string
}

func newCommandLauncher(t *testing.T, auth string) *commandLauncher {
	t.Helper()
	return &commandLauncher{t: t, auth: auth, peer: acptest.New(acptest.Options{})}
}

func (l *commandLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	l.mu.Lock()
	l.args = append(l.args, slices.Clone(req.Args))
	l.mu.Unlock()
	switch {
	case slices.Equal(req.Args, []string{"acp"}):
		return l.peer.Start(ctx, req)
	case slices.Equal(req.Args, []string{"--version"}):
		return newFixtureProcess(testVersion+"\n", ""), nil
	case slices.Equal(req.Args, []string{"auth", "list"}):
		return newFixtureProcess(l.auth, ""), nil
	default:
		l.t.Fatalf("unexpected process arguments: %q", req.Args)
		return nil, errors.New("unexpected fixture launch")
	}
}

func (l *commandLauncher) recordedArgs() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([][]string, len(l.args))
	for i := range l.args {
		out[i] = slices.Clone(l.args[i])
	}
	return out
}

type fixtureProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
}

func newFixtureProcess(stdout, stderr string) *fixtureProcess {
	return &fixtureProcess{
		stdin:  nopWriteCloser{Writer: io.Discard},
		stdout: io.NopCloser(bytes.NewBufferString(stdout)),
		stderr: io.NopCloser(bytes.NewBufferString(stderr)),
	}
}

func (p *fixtureProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *fixtureProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *fixtureProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *fixtureProcess) Kill() error           { return nil }
func (p *fixtureProcess) Wait() error           { return nil }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
