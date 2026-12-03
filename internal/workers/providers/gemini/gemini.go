// Package gemini adapts the Gemini CLI through its Agent Client Protocol mode.
//
// The adapter is a thin provider layer over internal/workers/acp. It supplies
// the ACP launch arguments, the account probe and the verified CLI versions.
// Nothing is verified by default: without pinned versions and a positive
// sign-in check, the worker reports unknown support and sessions fail closed.
// See docs/providers/gemini.md for the evidence and open facts.
package gemini

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

// Transport is the ACP transport used for this provider.
const Transport = workers.ACP

// launchArgs run the CLI in ACP server mode over stdio with approvals fixed to
// the CLI default. The CLI reference lists --experimental-acp instead; see
// docs/providers/gemini.md.
var launchArgs = []string{"--approval-mode", "default", "--acp"}

// envCommand is used to set HOME for the child process without a shell. The
// launcher interface passes only variable names from the host environment.
const envCommand = "/usr/bin/env"

// rateLimitCode is the HTTP-style status the ACP agent is expected to use for
// throttling. Unverified against Gemini; see docs/providers/gemini.md.
const rateLimitCode = 429

// quotaReason marks a 429 as quota exhaustion rather than a transient rate
// limit when it appears in the error data. Unverified against Gemini.
const quotaReason = "QUOTA_EXHAUSTED"

// Config selects one installed Gemini CLI and the account it must run as.
type Config struct {
	// Executable is the pinned absolute path of the CLI.
	Executable string
	// Verification lists the exact CLI versions that passed the ACP contract
	// suite. It is required; an empty value leaves the worker unverified.
	Verification acp.Verification
	// CredentialRef is the opaque reference to the account the worker uses.
	CredentialRef workers.CredentialRef
	// ProviderHome is the absolute directory that is this account's isolated
	// HOME. Every launch sets HOME to it, so Gemini's settings and cached
	// credentials stay in the provider home rather than the daemon's HOME.
	// It must be dedicated to CredentialRef and must not be the repository.
	// With a custom launcher it is a path in that launcher's filesystem.
	ProviderHome string
	// AuthCheck reports whether the configured account is signed in. It must
	// return Supported only after a positive check, and must not return or log
	// credential material. Nil reports Unknown, which fails closed.
	AuthCheck func(ctx context.Context, ref workers.CredentialRef) (workers.Support, error)
	// VerifySignIn checks this account, when no AuthCheck is supplied, on
	// each probed launch: the stored login (LoginHome) first, then an API key
	// with Google, then ACP session/new on the launch's own connection,
	// which is where Gemini loads the selected credentials. Start reuses that
	// session. No prompt is sent and no extra process is started.
	VerifySignIn bool
	// LoginHome is the daemon-side account directory whose .gemini holds
	// the stored login. When set, every launch reads its settings.json,
	// oauth_creds.json and google_accounts.json once, through descriptors
	// that never follow symlinks, and that snapshot decides whether the
	// launch may start (a Google login without a refresh token would make
	// Gemini run its interactive sign-in on the ACP stream), whether it
	// receives GEMINI_API_KEY, and what SeedLogin copies.
	LoginHome string
	// SeedLogin copies the snapshot into ProviderHome/.gemini through the
	// process's stdin before the CLI starts, for a writable home in another
	// filesystem (a sandbox's tmpfs). Gemini writes refreshed tokens and
	// session state under HOME. Nothing is written back: Google does not
	// rotate the refresh token. Requires LoginHome.
	SeedLogin bool
	// DisposableHome runs each launch in a new private directory on the
	// daemon (os.MkdirTemp) seeded like SeedLogin and removed once the
	// process is reaped, so probes leave no session records in an account
	// home. ProviderHome is then unused. Requires LoginHome and a launcher
	// that shares the daemon's filesystem.
	DisposableHome bool
	// HTTPClient validates an API key with Google during VerifySignIn. It
	// defaults to http.DefaultClient; the check is bounded by ProbeTimeout.
	HTTPClient *http.Client
	// EnvAllowlist names host variables the CLI needs (never values). The
	// default is PATH; HOME is always set by the adapter. GEMINI_API_KEY,
	// GOOGLE_API_KEY and GOOGLE_GENAI_API_KEY are always removed, and
	// GEMINI_API_KEY (metered) is added to a launch only when that launch's
	// LoginHome settings select gemini-api-key.
	EnvAllowlist []string
	// ProbeDir is the absolute working directory for capability probes.
	ProbeDir string
	// Launcher starts the process. It defaults to workers.LocalLauncher.
	Launcher workers.Launcher
	// SessionIDKey seals native session IDs so references survive restarts.
	SessionIDKey []byte
	// Models lists the operator-configured models this account may run. A
	// session's model is passed to the CLI as --model.
	Models []workers.ModelCapability
	// StartupTimeout, CancelGrace and PermissionTimeout override the ACP
	// adapter defaults when positive.
	StartupTimeout    time.Duration
	CancelGrace       time.Duration
	PermissionTimeout time.Duration
	Logger            *slog.Logger
	// ProbeTimeout bounds the sign-in check used by VerifySignIn.
	// It defaults to DefaultProbeTimeout and is capped at the ACP startup
	// timeout, which also bounds the whole probe.
	ProbeTimeout time.Duration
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

// New configures a Gemini CLI worker over ACP.
func New(cfg Config) (*acp.Worker, error) {
	fail := func(diagnostic string) error {
		return &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini,
			Transport: Transport, Diagnostic: diagnostic,
		}
	}
	if len(cfg.Verification.CLIVersions) == 0 || strings.TrimSpace(cfg.Verification.TestedRange) == "" ||
		cfg.Verification.At.IsZero() {
		return nil, fail("pin the verified Gemini CLI versions and test range")
	}
	if !filepath.IsAbs(cfg.ProviderHome) || filepath.Clean(cfg.ProviderHome) != cfg.ProviderHome ||
		cfg.ProviderHome == string(filepath.Separator) || strings.ContainsRune(cfg.ProviderHome, 0) {
		return nil, fail("provider home must be an absolute path dedicated to the configured account")
	}
	if cfg.LoginHome != "" && (!filepath.IsAbs(cfg.LoginHome) || strings.ContainsRune(cfg.LoginHome, 0)) {
		return nil, fail("login home must be an absolute path")
	}
	if (cfg.SeedLogin || cfg.DisposableHome) && cfg.LoginHome == "" {
		return nil, fail("seeding a Gemini home requires the account's login home")
	}
	if cfg.Launcher == nil && !cfg.DisposableHome {
		if info, err := os.Stat(cfg.ProviderHome); err != nil || !info.IsDir() {
			return nil, fail("provider home must be an existing directory dedicated to the configured account")
		}
	}
	env := []string{"PATH"}
	if len(cfg.EnvAllowlist) > 0 {
		env = withoutKeys(cfg.EnvAllowlist)
	}
	for _, m := range cfg.Models {
		if !modelPattern.MatchString(m.ID) {
			return nil, fail("invalid Gemini model identifier")
		}
	}
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultProbeTimeout
	}
	if cfg.StartupTimeout > 0 && probeTimeout > cfg.StartupTimeout {
		probeTimeout = cfg.StartupTimeout
	}
	cache := cfg.AuthCache
	if cache == nil {
		cache = acp.NewAuthCache(cfg.AuthCacheTTL, cfg.Now)
	}
	account := acp.AuthAccount(cfg.AuthScope, cfg.CredentialRef)
	isolated := homeLauncher{
		next: launcher, executable: cfg.Executable, home: cfg.ProviderHome, loginHome: cfg.LoginHome,
		seed: cfg.SeedLogin || cfg.DisposableHome, disposable: cfg.DisposableHome,
	}
	check := func(ctx context.Context, in acp.ProbeInput, snap *login) (workers.Support, error) {
		if cfg.AuthCheck != nil {
			return cfg.AuthCheck(ctx, in.CredentialRef)
		}
		if !cfg.VerifySignIn {
			return workers.Unknown, nil
		}
		client := cfg.HTTPClient
		if client == nil {
			client = http.DefaultClient
		}
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		return signIn(ctx, in, snap, client)
	}
	return acp.New(acp.Config{
		Provider:      workers.ProviderGemini,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Args:          slices.Clone(launchArgs),
		RequestArgs:   requestArgs,
		EnvAllowlist:  env,
		ProbeDir:      cfg.ProbeDir,
		Launcher:      isolated,
		Verification:  cfg.Verification,
		Probe:         probe(check, cache, account),
		AuthCache:     cache,
		AuthAccount:   account,
		SessionIDKey:  cfg.SessionIDKey,
		Models:        cfg.Models,
		Features: map[workers.Feature]workers.Support{
			// Mediation is unverified on the pinned build, so policy requiring
			// it fails closed rather than trusting ACP's generic support.
			workers.FeaturePermissionRequests: workers.Unknown,
			workers.FeaturePermissionPause:    workers.Unknown,
		},
		ClassifyError:     classifyError,
		StartupTimeout:    cfg.StartupTimeout,
		CancelGrace:       cfg.CancelGrace,
		PermissionTimeout: cfg.PermissionTimeout,
		ControlLimits:     "--approval-mode is fixed to default. Permission mediation, --sandbox behavior and their interaction with MuniBot policy are unverified on the pinned build.",
		Logger:            cfg.Logger,
	})
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// requestArgs applies the session's model with the documented --model flag.
// No model keeps the CLI default.
func requestArgs(req workers.StartRequest) ([]string, error) {
	if req.Model == "" {
		return nil, nil
	}
	if !modelPattern.MatchString(req.Model) {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderGemini,
			Transport: Transport, Diagnostic: "invalid Gemini model identifier",
		}
	}
	return []string{"--model", req.Model}, nil
}

// homeLauncher starts the pinned CLI with HOME set to the account's home.
// It runs `/usr/bin/env HOME=<home> NO_BROWSER=true <cli> <args>`, which
// sets the child environment without a shell; when seeding it runs seedLogin
// first. NO_BROWSER keeps a signed-out CLI from opening a browser on the
// daemon host. Any other executable is refused.
type homeLauncher struct {
	next       workers.Launcher
	executable string
	home       string
	// loginHome is the daemon-side stored login; see Config.LoginHome.
	loginHome  string
	seed       bool
	disposable bool
}

const shellCommand = "/bin/sh"

// seedLogin reads each login file as "<length>\n<bytes>" from stdin (dd
// reads one byte at a time, so the CLI keeps the rest of stdin) into a fresh
// owner-only $HOME/.gemini/<file>, skipping empty ones, then runs the CLI. A
// symlinked $HOME/.gemini is refused. The daemon read the files without
// following symlinks; nothing here opens the account's directory.
var seedLogin = `umask 077; d="$HOME/.gemini"; [ ! -L "$d" ] || exit 97; mkdir -p "$d" || exit 97; ` +
	`for f in ` + strings.Join(loginFiles[:], " ") + `; do IFS= read -r n || exit 97; ` +
	`case $n in ''|*[!0-9]*) exit 97;; esac; [ "$n" -le ` + strconv.Itoa(maxSeedBytes) + ` ] || exit 97; ` +
	`rm -f "$d/$f" || exit 97; ` +
	`if [ "$n" -gt 0 ]; then dd bs=1 count="$n" of="$d/$f" 2>/dev/null || exit 97; fi; done; exec "$@"`

func (l homeLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if req.Executable != l.executable {
		return nil, l.failure(workers.ErrConfigurationInvalid, "launch executable is not the pinned Gemini CLI", nil)
	}
	// The ACP adapter merges request allowlists; keys are decided here,
	// per launch, from the settings this launch uses.
	req.EnvAllowlist = withoutKeys(req.EnvAllowlist)
	var snap login
	if l.loginHome != "" {
		var err error
		if snap, err = readLogin(l.loginHome); err != nil {
			return nil, l.failure(workers.ErrConfigurationInvalid, "read the account's stored Gemini login", err)
		}
		if snap.blocked() {
			return nil, l.failure(workers.ErrAuthenticationRequired, "Gemini account is not signed in", nil)
		}
		if snap.usesAPIKey() {
			if snap.key == "" {
				return nil, l.failure(workers.ErrAuthenticationRequired, "Gemini API key is not set", nil)
			}
			req.EnvAllowlist = append(req.EnvAllowlist, apiKeyEnv)
		}
	}
	home := l.home
	if l.disposable {
		dir, err := os.MkdirTemp("", "munibot-gemini-home-")
		if err != nil {
			return nil, l.failure(workers.ErrProviderUnavailable, "create a disposable Gemini home", err)
		}
		home = dir
	}
	prefix := []string{"HOME=" + home, "NO_BROWSER=true"}
	for _, name := range pinnedEnv {
		if !slices.Contains(req.EnvAllowlist, name) {
			prefix = append(prefix, name+"=")
		}
	}
	if l.seed {
		prefix = append(prefix, shellCommand, "-c", seedLogin, "gemini-seed")
	}
	req.Executable = envCommand
	req.Args = append(append(prefix, l.executable), req.Args...)
	proc, err := l.next.Start(ctx, req)
	if err != nil {
		if l.disposable {
			_ = os.RemoveAll(home)
		}
		return nil, err
	}
	if l.seed {
		// A failed write makes the script exit before the CLI runs.
		_, _ = proc.Stdin().Write(snap.seed())
	}
	p := &launched{Process: proc}
	if l.loginHome != "" {
		p.login = &snap
	}
	if l.disposable {
		p.home = home
	}
	return p, nil
}

func (l homeLauncher) failure(kind workers.ErrorKind, diagnostic string, cause error) error {
	return &workers.Error{Kind: kind, Provider: workers.ProviderGemini, Transport: Transport, Diagnostic: diagnostic, Cause: cause}
}

// withoutKeys returns names without the API key variables.
func withoutKeys(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(keyEnv, n) })
}

// launched is a started CLI with the login snapshot it was given, so its
// sign-in check validates exactly those credentials. A disposable home is
// removed once the CLI is reaped.
type launched struct {
	workers.Process
	login *login
	home  string
	once  sync.Once
}

func (p *launched) Wait() error {
	err := p.Process.Wait()
	if p.home != "" {
		p.once.Do(func() { _ = os.RemoveAll(p.home) })
	}
	return err
}

// launchLogin returns the login snapshot the probed launch was given, or nil
// when it had none (no LoginHome).
func launchLogin(in acp.ProbeInput) *login {
	if p, ok := in.Process.(*launched); ok {
		return p.login
	}
	return nil
}

// classifyError maps ACP throttling to contract kinds. A 429 whose data names
// QUOTA_EXHAUSTED is quota exhaustion; any other 429 is a rate limit. Error
// text is untrusted and is never inspected.
func classifyError(e *acpsdk.RequestError) (workers.ErrorKind, bool) {
	if e.Code != rateLimitCode {
		return "", false
	}
	var detail struct {
		Reason string `json:"reason"`
	}
	if len(e.Data) > 0 && json.Unmarshal(e.Data, &detail) == nil && detail.Reason == quotaReason {
		return workers.ErrQuotaExhausted, true
	}
	return workers.ErrRateLimited, true
}

// probe reports the CLI version from the ACP initialize response and the
// account state from AuthCheck. It never reports the version as verified; the
// ACP adapter compares it with Verification. A cached result is keyed by the
// CLI version and the fingerprint of the credentials this launch was given,
// so it never covers a changed auth type, API key or login.
func probe(check func(context.Context, acp.ProbeInput, *login) (workers.Support, error), cache *acp.AuthCache, account workers.CredentialRef) acp.Probe {
	return func(ctx context.Context, in acp.ProbeInput) (acp.ProbeResult, error) {
		auth := workers.Unknown
		snap := launchLogin(in)
		version := in.Initialize.AgentVersion
		if snap != nil {
			version += "\x00" + snap.fingerprint()
		}
		if cache.Fresh(account, version) {
			auth = workers.Supported
		} else {
			gen := cache.Begin(account)
			s, err := check(ctx, in, snap)
			if err != nil {
				return acp.ProbeResult{}, &workers.Error{
					Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderGemini,
					Transport: Transport, Diagnostic: "Gemini sign-in check failed", Cause: err,
				}
			}
			auth = s
			if s == workers.Supported {
				cache.Remember(account, version, gen)
			}
		}
		return acp.ProbeResult{
			CLIVersion:     in.Initialize.AgentVersion,
			Authentication: auth,
			CredentialRef:  in.CredentialRef,
		}, nil
	}
}
