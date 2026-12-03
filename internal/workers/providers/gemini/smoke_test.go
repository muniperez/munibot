package gemini_test

import (
	"os"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/providers/gemini"
)

// TestSmokeCapabilities runs against a real Gemini CLI. It is opt-in with
// MUNIBOT_SMOKE=1 and never runs in CI. The operator supplies the absolute
// executable path, the exact version the CLI must report, the account
// reference and the isolated provider home. No credentials are read or logged.
//
// The account check runs ACP initialize and session/new with the isolated
// HOME; no prompt is sent.
func TestSmokeCapabilities(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to run the Gemini CLI smoke test")
	}
	exe := os.Getenv("GEMINI_SMOKE_EXECUTABLE")
	version := os.Getenv("GEMINI_SMOKE_CLI_VERSION")
	ref := workers.CredentialRef(os.Getenv("GEMINI_SMOKE_CREDENTIAL_REF"))
	home := os.Getenv("GEMINI_SMOKE_PROVIDER_HOME")
	if exe == "" || version == "" || ref == "" || home == "" {
		t.Fatal("GEMINI_SMOKE_EXECUTABLE, GEMINI_SMOKE_CLI_VERSION, GEMINI_SMOKE_CREDENTIAL_REF and GEMINI_SMOKE_PROVIDER_HOME are required")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	w, err := gemini.New(gemini.Config{
		Executable:    exe,
		Verification:  acp.Verification{CLIVersions: []string{version}, TestedRange: version, At: time.Now()},
		CredentialRef: ref,
		ProviderHome:  home,
		ProbeDir:      wd,
		VerifySignIn:  true,
		LoginHome:     home,
	})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(t.Context())
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if caps.Runtime.CLIVersion != version {
		t.Fatalf("CLI version = %q, want exact pinned %q", caps.Runtime.CLIVersion, version)
	}
	if caps.Transports[workers.ACP] != workers.Supported {
		t.Fatalf("ACP transport = %s, want supported for the pinned build", caps.Transports[workers.ACP])
	}
	if caps.Authentication != workers.Supported {
		t.Fatalf("authentication = %s, want supported after a positive account check", caps.Authentication)
	}
	t.Logf("cli=%s acp=%s authentication=%s", caps.Runtime.CLIVersion, caps.Transports[workers.ACP], caps.Authentication)
}
