package headless_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/contracttest"
	"github.com/muniperez/munibot/internal/workers/headless"
)

func TestMain(m *testing.M) {
	for i, a := range os.Args {
		if a == fakeFlag {
			// syscall.Exit skips the race runtime's one-second exit delay.
			syscall.Exit(runFakeCLI(os.Args[i+1:]))
		}
	}
	os.Exit(m.Run())
}

const testProvider workers.ProviderID = "fake-headless"
const testTransport workers.Transport = "headless-jsonl"

func parseProbe(out headless.ProbeOutput) (headless.ProbeResult, error) {
	var v struct {
		Version       string `json:"version"`
		Authenticated bool   `json:"authenticated"`
	}
	if out.Err != nil || json.Unmarshal(out.Stdout, &v) != nil {
		return headless.ProbeResult{}, &workers.Error{Kind: workers.ErrProviderUnavailable, Diagnostic: "probe failed"}
	}
	if !v.Authenticated {
		return headless.ProbeResult{}, &workers.Error{Kind: workers.ErrAuthenticationRequired}
	}
	return headless.ProbeResult{CLIVersion: v.Version, Authentication: workers.Supported}, nil
}

func newSpec(t *testing.T, scenario contracttest.Scenario, mediate bool) headless.Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := headless.Spec{
		Provider: testProvider, Transport: testTransport, Executable: exe,
		ProbeArgs:     []string{fakeFlag, "status", string(scenario)},
		ParseProbe:    parseProbe,
		AcceptVersion: func(v string) bool { return strings.HasPrefix(v, "1.") },
		BuildCommand: func(r headless.CommandRequest) (headless.Command, error) {
			args := []string{fakeFlag, "run", string(scenario)}
			if r.Resume != nil {
				args = append(args, string(r.Resume.ID))
			}
			return headless.Command{Args: args, Stdin: []byte(fakePrompt + "\n")}, nil
		},
		SupportsResume: true,
		Redact:         func(s string) string { return strings.ReplaceAll(s, contracttest.SecretMarker, "[redacted]") },
		Features: map[workers.Feature]workers.Support{
			workers.FeatureUsage: workers.Supported, workers.FeatureQuota: workers.Supported,
			workers.FeatureSandboxControls: workers.Unsupported,
		},
	}
	if mediate {
		spec.Mediation = &headless.Mediation{Respond: func(id string, d workers.PermissionDecision) ([]byte, error) {
			b, err := json.Marshal(map[string]string{"id": id, "decision": string(d)})
			return append(b, '\n'), err
		}}
	}
	return spec
}

func newFixture(t *testing.T, scenario contracttest.Scenario, mediate bool) contracttest.Fixture {
	t.Helper()
	spec := newSpec(t, scenario, mediate)
	if scenario == contracttest.MissingCLI {
		spec.Executable += "-missing"
	}
	w, err := headless.New(spec)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	req := workers.StartRequest{
		Provider: testProvider, Transport: testTransport, WorkspaceID: "workspace", TaskID: "task",
		AttemptID: "attempt", WorkingDir: dir, Prompt: "do the thing",
		Policy: workers.PolicyContext{Role: workers.RoleDelegated},
	}
	switch scenario {
	case contracttest.StartupTimeout:
		req.Limits.Deadline = time.Now().Add(-time.Second)
	case contracttest.SessionDeadline:
		req.Limits.SessionTimeout = 100 * time.Millisecond
	case contracttest.OutputLimit:
		req.Limits.MaxOutputBytes = 200
	}
	return contracttest.Fixture{
		Worker: w, Request: req,
		ExpectedFeatures: map[workers.Feature]workers.Support{
			workers.FeatureStreaming: workers.Supported, workers.FeatureSandboxControls: workers.Unsupported,
			workers.FeatureToolControls: workers.Unknown,
		},
	}
}

func TestContract(t *testing.T) {
	contracttest.Run(t, func(t *testing.T, s contracttest.Scenario) contracttest.Fixture {
		return newFixture(t, s, s == contracttest.Permission || s == contracttest.ExpiredPermission)
	})
}

// Without mediation the permission scenarios must fail closed at startup.
func TestContractWithoutMediation(t *testing.T) {
	contracttest.Run(t, func(t *testing.T, s contracttest.Scenario) contracttest.Fixture {
		return newFixture(t, s, false)
	})
}

func start(t *testing.T, scenario contracttest.Scenario, mutate func(*workers.StartRequest)) (workers.Session, error) {
	t.Helper()
	f := newFixture(t, scenario, false)
	if mutate != nil {
		mutate(&f.Request)
	}
	s, err := f.Worker.Start(t.Context(), f.Request)
	if s != nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

func drain(t *testing.T, s workers.Session) []workers.Event {
	t.Helper()
	var events []workers.Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				return events
			}
			events = append(events, e)
		case <-timeout:
			t.Fatal("events did not terminate")
		}
	}
}

func TestReadyEventsAreNormalized(t *testing.T) {
	s, err := start(t, "ready", nil)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []workers.EventKind
	for _, e := range drain(t, s) {
		kinds = append(kinds, e.Kind)
		if e.Kind == workers.EventDiagnostic && strings.Contains(e.Diagnostic.Message, contracttest.SecretMarker) {
			t.Fatal("secret leaked into diagnostic")
		}
	}
	want := []workers.EventKind{workers.EventSessionStarted, workers.EventAssistantMessage, workers.EventDiagnostic,
		workers.EventToolActivity, workers.EventSessionFinished}
	if len(kinds) != len(want) {
		t.Fatalf("events: got %v want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events: got %v want %v", kinds, want)
		}
	}
	if s.ID() != "sess-1" {
		t.Fatalf("session ID should adopt the native ID, got %q", s.ID())
	}
}

func TestStartupTimeoutWhenCLIIsSilent(t *testing.T) {
	_, err := start(t, "hang", func(r *workers.StartRequest) { r.Limits.StartupTimeout = 200 * time.Millisecond })
	if !errors.Is(err, workers.ErrStartupTimeout) {
		t.Fatalf("got %v", err)
	}
}

func TestExitFailureIsClassifiedWithoutLeakingStderr(t *testing.T) {
	_, err := start(t, "exit_quota", nil)
	if !errors.Is(err, workers.ErrQuotaExhausted) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "synthetic plan") {
		t.Fatal("stderr text leaked into error")
	}
}

func TestResumeRejectsMismatchedReference(t *testing.T) {
	f := newFixture(t, contracttest.Resume, false)
	req := workers.ResumeRequest{StartRequest: f.Request, Reference: workers.SessionReference{
		ID: "sess-1", Provider: testProvider, Transport: testTransport, WorkspaceID: "other",
		TaskID: "task", WorkingDir: f.Request.WorkingDir,
	}}
	s, err := f.Worker.Resume(t.Context(), req)
	if s != nil || !errors.Is(err, workers.ErrResumeExpired) {
		t.Fatalf("got %v, %v", s, err)
	}
}

func TestRejectsMismatchedRequestAndUnpinnedExecutable(t *testing.T) {
	f := newFixture(t, "ready", false)
	f.Request.Provider = workers.ProviderCodex
	if _, err := f.Worker.Start(t.Context(), f.Request); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("got %v", err)
	}
	spec := newSpec(t, "ready", false)
	spec.Executable = "relative-cli"
	if _, err := headless.New(spec); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("got %v", err)
	}
}

func TestUnmediatedPermissionRequestFailsClosed(t *testing.T) {
	spec := newSpec(t, contracttest.Permission, false)
	w, err := headless.New(spec)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, contracttest.Permission, false)
	s, err := w.Start(t.Context(), f.Request)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := drain(t, s)
	r := events[len(events)-1].Result
	if r == nil || r.Error == nil || !errors.Is(r.Error, workers.ErrPermissionDenied) {
		t.Fatalf("got %+v", r)
	}
}

func TestCapabilitiesDeclareNoMediationByDefault(t *testing.T) {
	f := newFixture(t, "ready", false)
	c, err := f.Worker.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.Features[workers.FeaturePermissionRequests] != workers.Unsupported || c.Features[workers.FeaturePermissionPause] != workers.Unsupported {
		t.Fatalf("features: %v", c.Features)
	}
	if c.Runtime.CLIVersion != "1.2.3" {
		t.Fatalf("version %q", c.Runtime.CLIVersion)
	}
}
