// Package copilot adapts GitHub Copilot CLI through its Agent Client Protocol
// server (`copilot --acp --stdio`) using the generic ACP adapter.
//
// Copilot CLI has no read-only authentication status command, so the account
// check is an operator-supplied hook (Config.VerifyAccount). Without it the
// worker fails closed: authentication stays unknown and sessions are refused.
// See docs/providers/copilot.md for verified facts and open questions.
package copilot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

const (
	// VerifiedCLIVersion is the Copilot CLI release exercised by the
	// provider smoke test (MUNIBOT_SMOKE=1).
	VerifiedCLIVersion = "1.0.117"
	// VerifiedRange documents the tested range; only exact versions in
	// VerifiedCLIVersions are accepted.
	VerifiedRange = "1.0.117"

	maxProbeOutput = 4 << 10
	probeTimeout   = 10 * time.Second
)

// VerifiedCLIVersions are the exact releases the registry may select.
var VerifiedCLIVersions = []string{VerifiedCLIVersion}

// VerifiedAt is the date of the recorded live verification.
var VerifiedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// AccountVerifier positively confirms that the isolated Copilot home or token
// the process will use belongs to ref and holds a Copilot entitlement. It must
// not return or log credential material. Return false with a nil error when
// the account is signed out.
type AccountVerifier func(ctx context.Context, ref workers.CredentialRef) (bool, error)

// Config selects one installed Copilot CLI and account.
type Config struct {
	// Executable is the absolute path of the pinned `copilot` binary.
	Executable    string
	CredentialRef workers.CredentialRef
	// VerifyAccount is required for the worker to report authentication.
	VerifyAccount AccountVerifier
	// SessionIDKey (32+ bytes) enables resumable opaque session IDs.
	SessionIDKey []byte
	// EnvAllowlist replaces DefaultEnvAllowlist when non-empty. Names only.
	EnvAllowlist []string
	// Models lists the model IDs the operator's entitlement allows. Copilot's
	// catalog is account-dependent and has no verified offline source, so
	// none are assumed; with none configured only the CLI default is usable.
	Models []workers.ModelCapability
	// ProbeDir is the absolute probe working directory; defaults to the
	// executable's directory.
	ProbeDir string
	Launcher workers.Launcher
	Logger   *slog.Logger
}

// DefaultEnvAllowlist names the variables Copilot CLI needs. Credentials come
// from an isolated COPILOT_HOME or COPILOT_GITHUB_TOKEN, never from arguments.
func DefaultEnvAllowlist() []string {
	return []string{"HOME", "PATH", "COPILOT_HOME", "COPILOT_CACHE_HOME", "COPILOT_GITHUB_TOKEN"}
}

// ACPConfig builds the generic ACP configuration for Copilot CLI. A composer
// may use it directly to adjust timeouts or hooks.
func ACPConfig(cfg Config) acp.Config {
	env := cfg.EnvAllowlist
	if len(env) == 0 {
		env = DefaultEnvAllowlist()
	}
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	p := &prober{cfg: cfg, launcher: launcher, env: env}
	return acp.Config{
		Provider:      workers.ProviderCopilot,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Args:          []string{"--acp", "--stdio", "--no-auto-update"},
		RequestArgs:   requestArgs,
		EnvAllowlist:  env,
		ProbeDir:      cfg.ProbeDir,
		Launcher:      launcher,
		Verification: acp.Verification{
			CLIVersions: VerifiedCLIVersions,
			TestedRange: VerifiedRange,
			At:          VerifiedAt,
		},
		Probe:        p.probe,
		SessionIDKey: cfg.SessionIDKey,
		Models:       cfg.Models,
		ControlLimits: "Tool permission requests are mediated over ACP session/request_permission. " +
			"Tool allow/deny lists and sandbox flags are fixed at server start and are not controlled per session by MuniBot.",
		Logger: cfg.Logger,
	}
}

// New returns a Copilot worker over ACP.
func New(cfg Config) (*acp.Worker, error) {
	return acp.New(ACPConfig(cfg))
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// requestArgs passes the model as a validated flag value. An empty model or
// "auto" lets Copilot choose.
func requestArgs(req workers.StartRequest) ([]string, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" || model == "auto" {
		return nil, nil
	}
	if !modelPattern.MatchString(model) {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCopilot,
			Transport: workers.ACP, Diagnostic: "invalid Copilot model identifier",
		}
	}
	return []string{"--model", model}, nil
}

type prober struct {
	cfg      Config
	launcher workers.Launcher
	env      []string
}

var versionPattern = regexp.MustCompile(`^GitHub Copilot CLI (\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)

func (p *prober) probe(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
	version, err := p.version(ctx, in.WorkingDir)
	if err != nil {
		return acp.ProbeResult{}, err
	}
	res := acp.ProbeResult{CLIVersion: version, Authentication: workers.Unknown}
	if p.cfg.VerifyAccount == nil {
		return res, nil
	}
	ok, err := p.cfg.VerifyAccount(ctx, in.CredentialRef)
	switch {
	case err != nil:
		return acp.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderCopilot,
			Transport: workers.ACP, Diagnostic: "Copilot account could not be verified", Cause: err,
		}
	case !ok:
		return acp.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderCopilot,
			Transport: workers.ACP, Diagnostic: "Copilot is not signed in for the configured account",
		}
	}
	res.Authentication = workers.Supported
	res.CredentialRef = in.CredentialRef
	return res, nil
}

// version runs `copilot version` through the launcher and parses its first
// line, which is "GitHub Copilot CLI X.Y.Z".
func (p *prober) version(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if dir == "" {
		dir = p.cfg.ProbeDir
	}
	proc, err := p.launcher.Start(ctx, workers.LaunchRequest{
		Executable: p.cfg.Executable, Args: []string{"version"}, WorkingDir: dir, EnvAllowlist: p.env,
	})
	if err != nil {
		return "", p.unavailable("Copilot version probe could not start", err)
	}
	_ = proc.Stdin().Close()
	go func() { _, _ = io.Copy(io.Discard, proc.Stderr()) }()
	done := make(chan struct{})
	var out []byte
	var readErr error
	go func() {
		defer close(done)
		out, readErr = io.ReadAll(io.LimitReader(proc.Stdout(), maxProbeOutput))
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = proc.Kill()
		_ = proc.Stdout().Close()
		<-done
	}
	waitErr := proc.Wait()
	if ctx.Err() != nil {
		return "", p.unavailable("Copilot version probe timed out", ctx.Err())
	}
	if err := errors.Join(readErr, waitErr); err != nil {
		return "", p.unavailable("Copilot version probe failed", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", p.unavailable("Copilot version output was not recognized", fmt.Errorf("unexpected version output"))
	}
	return m[1], nil
}

func (p *prober) unavailable(diagnostic string, cause error) error {
	return &workers.Error{
		Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderCopilot,
		Transport: workers.ACP, Diagnostic: diagnostic, Cause: cause,
	}
}
