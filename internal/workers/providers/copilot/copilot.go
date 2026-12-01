// Package copilot adapts GitHub Copilot CLI through its Agent Client Protocol
// server (`copilot --acp --stdio`) using the generic ACP adapter.
//
// Copilot CLI has no read-only authentication status command, so serve
// verifies sign-in with a short, tool-denied, non-interactive prompt.
// See docs/providers/copilot.md for verified facts and open questions.
package copilot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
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
	// VerifyAccount overrides the optional live prompt check.
	VerifyAccount AccountVerifier
	// VerifyWithPrompt checks this isolated account with a live model request
	// when no explicit verifier is supplied.
	VerifyWithPrompt bool
	// SessionIDKey (32+ bytes) enables resumable opaque session IDs.
	SessionIDKey []byte
	// Home is the account's isolated, absolute home directory. Copilot runs
	// with HOME=Home and COPILOT_HOME=Home/.copilot, so its stored login and
	// state never come from the host user's home. Copilot writes logs,
	// caches and session state there, so it must be writable.
	Home string
	// CredentialDir, when set, is an absolute directory holding a stored
	// Copilot login (for example a read-only sandbox credential mount). Each
	// launch copies its .copilot/config.json and .copilot/settings.json into
	// Home/.copilot first, because Copilot cannot run from a read-only home.
	CredentialDir string
	// PassToken forwards COPILOT_GITHUB_TOKEN from the host environment. Set
	// it only when that variable is scoped to this account. GH_TOKEN,
	// GITHUB_TOKEN and any other inherited variable are never forwarded.
	PassToken bool
	// Models lists the model IDs the operator's entitlement allows. Copilot's
	// catalog is account-dependent and has no verified offline source, so
	// none are assumed; with none configured only the CLI default is usable.
	Models []workers.ModelCapability
	// ProbeDir is the absolute probe working directory; defaults to the
	// executable's directory.
	ProbeDir string
	Launcher workers.Launcher
	Logger   *slog.Logger
	// AuthCacheTTL is how long a positive sign-in result is reused per
	// account and CLI version. Zero uses acp.DefaultAuthCacheTTL; negative
	// disables caching. An authentication error from a session invalidates it.
	AuthCacheTTL time.Duration
	// AuthCache, when set, is shared with other bindings of the same account
	// (for example the daemon's routing probe and each sandbox); AuthScope
	// must then identify provider and account home so keys match. Without
	// one, the worker keeps a private cache.
	AuthCache *acp.AuthCache
	AuthScope string
	// Now is a clock for tests.
	Now func() time.Time
}

// isolatedLauncher runs Copilot under `env` so HOME and COPILOT_HOME point at
// the account's own directory regardless of the host environment, and filters
// the environment names a launch may inherit. The assignments are not secret.
type isolatedLauncher struct {
	inner     workers.Launcher
	home      string
	credDir   string
	passToken bool
}

const (
	envBinary   = "/usr/bin/env"
	shellBinary = "/bin/sh"
)

// seedLogin copies the stored login files from "$1" (the credential
// directory's .copilot) into the writable COPILOT_HOME as owner-writable
// files (the source may be read-only), then runs the CLI.
// Paths are passed as arguments, never interpolated into the script.
const seedLogin = `set -e; umask 077; mkdir -p "$COPILOT_HOME"; ` +
	`for f in config.json settings.json; do if [ -f "$1/$f" ]; then rm -f "$COPILOT_HOME/$f"; cat "$1/$f" > "$COPILOT_HOME/$f"; fi; done; ` +
	`shift; exec "$@"`

// allowlist keeps PATH (and the account token when enabled). Inherited HOME,
// COPILOT_HOME, GH_TOKEN and GITHUB_TOKEN are always dropped.
func (l *isolatedLauncher) allowlist(requested []string) []string {
	out := []string{"PATH"}
	if l.passToken {
		out = append(out, "COPILOT_GITHUB_TOKEN")
	}
	for _, name := range requested {
		switch name {
		case "HOME", "COPILOT_HOME", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_GITHUB_TOKEN", "PATH":
		default:
			out = append(out, name)
		}
	}
	return out
}

func (l *isolatedLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	req.Args = append([]string{
		"HOME=" + l.home,
		"COPILOT_HOME=" + filepath.Join(l.home, ".copilot"),
		"COPILOT_DISABLE_LOGIN_SHELL_ENV=1",
	}, append(l.seed(), append([]string{req.Executable}, req.Args...)...)...)
	req.Executable = envBinary
	req.EnvAllowlist = l.allowlist(req.EnvAllowlist)
	return l.inner.Start(ctx, req)
}

func (l *isolatedLauncher) seed() []string {
	if l.credDir == "" {
		return nil
	}
	return []string{shellBinary, "-c", seedLogin, "copilot-login", filepath.Join(l.credDir, ".copilot")}
}

// ACPConfig builds the generic ACP configuration for Copilot CLI. A composer
// may use it directly to adjust timeouts or hooks.
func ACPConfig(cfg Config) (acp.Config, error) {
	if !filepath.IsAbs(cfg.Home) || filepath.Clean(cfg.Home) == string(filepath.Separator) ||
		strings.ContainsRune(cfg.Home, 0) {
		return acp.Config{}, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCopilot, Transport: workers.ACP,
			Diagnostic: "Copilot requires an absolute isolated per-account home directory",
		}
	}
	if cfg.CredentialDir != "" && (!filepath.IsAbs(cfg.CredentialDir) || strings.ContainsRune(cfg.CredentialDir, 0) ||
		filepath.Clean(cfg.CredentialDir) == filepath.Clean(cfg.Home)) {
		return acp.Config{}, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCopilot, Transport: workers.ACP,
			Diagnostic: "Copilot credential directory must be absolute and differ from its home",
		}
	}
	inner := cfg.Launcher
	if inner == nil {
		inner = workers.LocalLauncher{}
	}
	launcher := &isolatedLauncher{inner: inner, home: filepath.Clean(cfg.Home), passToken: cfg.PassToken}
	if cfg.CredentialDir != "" {
		launcher.credDir = filepath.Clean(cfg.CredentialDir)
	}
	env := launcher.allowlist(nil)
	cache := cfg.AuthCache
	if cache == nil {
		cache = acp.NewAuthCache(cfg.AuthCacheTTL, cfg.Now)
	}
	account := acp.AuthAccount(cfg.AuthScope, cfg.CredentialRef)
	p := &prober{cfg: cfg, launcher: launcher, env: env, cache: cache, account: account}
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
		AuthCache:    cache,
		AuthAccount:  account,
		SessionIDKey: cfg.SessionIDKey,
		Models:       cfg.Models,
		ControlLimits: "Tool permission requests are mediated over ACP session/request_permission. " +
			"Tool allow/deny lists and sandbox flags are fixed at server start and are not controlled per session by MuniBot.",
		Logger: cfg.Logger,
	}, nil
}

// New returns a Copilot worker over ACP.
func New(cfg Config) (*acp.Worker, error) {
	c, err := ACPConfig(cfg)
	if err != nil {
		return nil, err
	}
	return acp.New(c)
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
	cache    *acp.AuthCache
	account  workers.CredentialRef
}

var versionPattern = regexp.MustCompile(`^GitHub Copilot CLI (\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\b`)

func (p *prober) probe(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
	version, err := p.version(ctx, in.WorkingDir)
	if err != nil {
		return acp.ProbeResult{}, err
	}
	res := acp.ProbeResult{CLIVersion: version, Authentication: workers.Unknown}
	if p.cache.Fresh(p.account, version) {
		res.Authentication, res.CredentialRef = workers.Supported, in.CredentialRef
		return res, nil
	}
	gen := p.cache.Begin(p.account)
	var ok bool
	switch {
	case p.cfg.VerifyAccount != nil:
		ok, err = p.cfg.VerifyAccount(ctx, in.CredentialRef)
	case p.cfg.VerifyWithPrompt:
		ok, err = p.verifyPrompt(ctx)
		if err == nil && !ok {
			// An unrecognized reply is inconclusive, not a rejection.
			return res, nil
		}
	default:
		return res, nil
	}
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
	p.cache.Remember(p.account, version, gen)
	res.Authentication = workers.Supported
	res.CredentialRef = in.CredentialRef
	return res, nil
}

// version runs `copilot version` through the launcher and parses its first
// line, which is "GitHub Copilot CLI X.Y.Z".
func (p *prober) version(ctx context.Context, dir string) (string, error) {
	out, err := p.capture(ctx, dir, "version")
	if err != nil {
		return "", p.unavailable("Copilot version probe failed", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", p.unavailable("Copilot version output was not recognized", fmt.Errorf("unexpected version output"))
	}
	return m[1], nil
}

func (p *prober) verifyPrompt(ctx context.Context) (bool, error) {
	args := append([]string{"--no-auto-update", "--disable-builtin-mcps", "--no-custom-instructions"}, denyAllTools...)
	out, err := p.capture(ctx, p.cfg.Home, append(args, "--silent", "--prompt", "Respond with exactly MUNIBOT_AUTH_OK. Do not use any tools.")...)
	return normalizeReply(out) == authReply, err
}

const authReply = "MUNIBOT_AUTH_OK"

// denyAllTools denies every built-in tool kind for the sign-in prompt.
// Copilot rejects a bare "*" rule ("Invalid rule format").
var denyAllTools = []string{"--deny-tool=shell", "--deny-tool=write", "--deny-tool=read", "--deny-tool=url", "--deny-tool=memory"}

// normalizeReply accepts only the exact token, optionally wrapped in
// whitespace, quotes or backticks and followed by "." or "!". Anything else,
// including symbols or words around the token, is a mismatch.
func normalizeReply(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ".!\"'`")
	s = strings.TrimLeft(s, "\"'`")
	return strings.ToUpper(strings.TrimSpace(s))
}

func (p *prober) capture(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if dir == "" {
		dir = p.cfg.ProbeDir
	}
	proc, err := p.launcher.Start(ctx, workers.LaunchRequest{
		Executable: p.cfg.Executable, Args: args, WorkingDir: dir, EnvAllowlist: p.env,
	})
	if err != nil {
		return "", errors.New("Copilot probe could not start")
	}
	_ = proc.Stdin().Close()
	stdout, stderr := proc.Stdout(), proc.Stderr()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, stderr)
	}()
	done := make(chan struct{})
	var out []byte
	var readErr error
	go func() {
		defer close(done)
		out, readErr = io.ReadAll(io.LimitReader(stdout, maxProbeOutput+1))
		_, _ = io.Copy(io.Discard, stdout)
		<-stderrDone
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = proc.Kill()
		_ = stdout.Close()
		_ = stderr.Close()
		<-done
	}
	waitErr := proc.Wait()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err := errors.Join(readErr, waitErr); err != nil {
		return "", errors.New("Copilot probe did not exit successfully")
	}
	if len(out) > maxProbeOutput {
		return "", errors.New("Copilot probe output limit exceeded")
	}
	return string(out), nil
}

func (p *prober) unavailable(diagnostic string, cause error) error {
	return &workers.Error{
		Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderCopilot,
		Transport: workers.ACP, Diagnostic: diagnostic, Cause: cause,
	}
}
