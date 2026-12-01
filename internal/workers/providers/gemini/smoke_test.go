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
// executable path, the pinned version it must report, and the non-secret
// account reference. No credentials are read or logged.
func TestSmokeCapabilities(t *testing.T) {
	if os.Getenv("MUNIBOT_SMOKE") != "1" {
		t.Skip("set MUNIBOT_SMOKE=1 to run the Gemini CLI smoke test")
	}
	exe := os.Getenv("GEMINI_SMOKE_EXECUTABLE")
	version := os.Getenv("GEMINI_SMOKE_CLI_VERSION")
	ref := workers.CredentialRef(os.Getenv("GEMINI_SMOKE_CREDENTIAL_REF"))
	if exe == "" || version == "" || ref == "" {
		t.Fatal("GEMINI_SMOKE_EXECUTABLE, GEMINI_SMOKE_CLI_VERSION and GEMINI_SMOKE_CREDENTIAL_REF are required")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	w, err := gemini.New(gemini.Config{
		Executable:    exe,
		Verification:  acp.Verification{CLIVersions: []string{version}, TestedRange: version, At: time.Now()},
		CredentialRef: ref,
		ProbeDir:      wd,
	})
	if err != nil {
		t.Fatal(err)
	}
	caps, err := w.Capabilities(t.Context())
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	t.Logf("cli=%s authentication=%s acp=%s", caps.Runtime.CLIVersion, caps.Authentication, caps.Transports[workers.ACP])
}
