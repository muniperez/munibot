package gemini_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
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
// The account check runs one headless prompt with the isolated HOME and
// accepts only a JSON result with a non-empty response and no error, as the
// headless reference documents. It runs at most once per test.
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
	var once sync.Once
	var signedIn workers.Support
	var checkErr error
	w, err := gemini.New(gemini.Config{
		Executable:    exe,
		Verification:  acp.Verification{CLIVersions: []string{version}, TestedRange: version, At: time.Now()},
		CredentialRef: ref,
		ProviderHome:  home,
		ProbeDir:      wd,
		AuthCheck: func(ctx context.Context, _ workers.CredentialRef) (workers.Support, error) {
			once.Do(func() { signedIn, checkErr = headlessSignedIn(ctx, exe, home, wd) })
			return signedIn, checkErr
		},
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

// headlessSignedIn runs one JSON headless prompt under the isolated HOME. It
// returns Supported only when the documented response field is present and no
// error is reported. Output is not logged.
func headlessSignedIn(ctx context.Context, exe, home, dir string) (workers.Support, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-p", "Reply with OK.", "--output-format", "json")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return workers.Unknown, err
	}
	var result struct {
		Response string          `json:"response"`
		Error    json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &result); err != nil {
		return workers.Unknown, err
	}
	if strings.TrimSpace(result.Response) == "" || len(result.Error) > 0 {
		return workers.Unknown, nil
	}
	return workers.Supported, nil
}
