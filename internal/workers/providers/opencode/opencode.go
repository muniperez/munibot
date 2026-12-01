// Package opencode adapts OpenCode's ACP mode for explicitly configured
// uncovered models. It never selects a model or provider on its own.
package opencode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

const (
	Transport            workers.Transport = workers.ACP
	probeTimeout                           = 10 * time.Second
	probeTeardownTimeout                   = 2 * time.Second
	maxProbeOutput                         = 1 << 20
)

// Config selects one OpenCode installation, account reference, and explicit
// set of model IDs. Models use OpenCode's provider/model format; they are not
// discovered or selected implicitly.
type Config struct {
	Executable    string
	ProbeDir      string
	CredentialRef workers.CredentialRef
	Launcher      workers.Launcher
	EnvAllowlist  []string
	HomeDir       string
	XDGDataHome   string
	XDGConfigHome string
	Models        []string

	// Verification must describe an exact CLI release that passed live
	// provider verification. Empty metadata keeps ACP unavailable in the
	// workers registry.
	Verification acp.Verification
	SessionIDKey []byte
	Logger       *slog.Logger
}

// New constructs an OpenCode worker for explicit registration by the
// application composer. Calling New does not register or enable the worker.
func New(cfg Config) (*acp.Worker, error) {
	fail := func(diagnostic string) error {
		return &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderOpenCode,
			Transport: Transport, Diagnostic: diagnostic,
		}
	}
	if strings.TrimSpace(string(cfg.CredentialRef)) == "" {
		return nil, fail("OpenCode requires an account reference")
	}
	models, providers, err := configuredModels(cfg.Models)
	if err != nil {
		return nil, fail(err.Error())
	}
	env := slices.Clone(cfg.EnvAllowlist)
	if err := validateAccountEnvironment(cfg, env); err != nil {
		return nil, fail(err.Error())
	}
	cfg.EnvAllowlist = env

	return acp.New(acp.Config{
		Provider:      workers.ProviderOpenCode,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Args:          []string{"acp"},
		ProbeDir:      cfg.ProbeDir,
		Launcher:      cfg.Launcher,
		EnvAllowlist:  env,
		Verification:  cfg.Verification,
		Probe: func(ctx context.Context, input acp.ProbeInput) (acp.ProbeResult, error) {
			return probe(ctx, cfg, providers, input)
		},
		Models: models,
		Features: map[workers.Feature]workers.Support{
			workers.FeatureUsage:           workers.Unknown,
			workers.FeatureQuota:           workers.Unknown,
			workers.FeatureRateLimit:       workers.Unknown,
			workers.FeatureToolControls:    workers.Unknown,
			workers.FeatureSandboxControls: workers.Unknown,
		},
		ControlLimits: "OpenCode uses its configured provider credentials and project configuration; model billing, account isolation, and repository-config behavior must be verified for the operator's setup.",
		ConfigureSession: func(ctx context.Context, conn *acpsdk.ClientSideConnection, sessionID acpsdk.SessionId, req workers.StartRequest) error {
			return configureModel(ctx, conn, sessionID, req.Model)
		},
		SessionIDKey: cfg.SessionIDKey,
		Logger:       cfg.Logger,
	})
}

func configuredModels(ids []string) ([]workers.ModelCapability, []string, error) {
	if len(ids) == 0 {
		return nil, nil, errors.New("configure at least one explicitly uncovered model")
	}
	models := make([]workers.ModelCapability, 0, len(ids))
	providers := make([]string, 0, len(ids))
	seenModels := make(map[string]bool, len(ids))
	seenProviders := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) != id || strings.ContainsAny(id, "\x00\r\n\t ") {
			return nil, nil, errors.New("model IDs must be trimmed provider/model names")
		}
		provider, model, ok := strings.Cut(id, "/")
		if !ok || provider == "" || model == "" || seenModels[id] {
			return nil, nil, errors.New("model IDs must be unique provider/model names")
		}
		seenModels[id] = true
		models = append(models, workers.ModelCapability{ID: id})
		if !seenProviders[provider] {
			seenProviders[provider] = true
			providers = append(providers, provider)
		}
	}
	return models, providers, nil
}

func probe(ctx context.Context, cfg Config, providers []string, input acp.ProbeInput) (acp.ProbeResult, error) {
	if input.CredentialRef != cfg.CredentialRef {
		return acp.ProbeResult{}, providerError(workers.ErrAuthenticationRejected, "the requested OpenCode account does not match configuration", nil)
	}

	versionOutput, _, err := runProbeCommand(ctx, cfg, "--version")
	if err != nil {
		return acp.ProbeResult{}, classifyProbeError(err, "OpenCode version probe failed", workers.ErrProviderUnavailable)
	}
	version, ok := parseVersion(versionOutput)
	if !ok {
		return acp.ProbeResult{}, providerError(workers.ErrOutputProtocolInvalid, "OpenCode returned an invalid version response", nil)
	}

	authOutput, authStderr, err := runProbeCommand(ctx, cfg, "auth", "list")
	if err != nil {
		return acp.ProbeResult{}, classifyProbeError(err, "OpenCode authentication probe failed", workers.ErrAuthenticationRequired)
	}
	authOutput = append(authOutput, '\n')
	authOutput = append(authOutput, authStderr...)
	if !hasConfiguredProviderAuth(authOutput, providers) {
		return acp.ProbeResult{}, providerError(workers.ErrAuthenticationRequired, "OpenCode has no positively verified credentials for every configured model provider", nil)
	}
	return acp.ProbeResult{
		CLIVersion:     version,
		Authentication: workers.Supported,
		CredentialRef:  cfg.CredentialRef,
	}, nil
}

func validateAccountEnvironment(cfg Config, allowlist []string) error {
	values := []struct {
		name string
		path string
	}{
		{name: "HOME", path: cfg.HomeDir},
		{name: "XDG_DATA_HOME", path: cfg.XDGDataHome},
		{name: "XDG_CONFIG_HOME", path: cfg.XDGConfigHome},
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if !filepath.IsAbs(value.path) || strings.TrimSpace(value.path) != value.path {
			return errors.New("OpenCode requires absolute, explicit HOME, XDG_DATA_HOME, and XDG_CONFIG_HOME paths")
		}
		if !slices.Contains(allowlist, value.name) {
			return errors.New("OpenCode environment allowlist must include HOME, XDG_DATA_HOME, and XDG_CONFIG_HOME")
		}
		actual, ok := os.LookupEnv(value.name)
		if !ok || filepath.Clean(actual) != filepath.Clean(value.path) {
			return errors.New("configured OpenCode account paths must match the daemon environment")
		}
		clean := filepath.Clean(value.path)
		if seen[clean] {
			return errors.New("OpenCode account paths must be distinct")
		}
		seen[clean] = true
	}
	return nil
}

func runProbeCommand(parent context.Context, cfg Config, args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	launcher := cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	dir := cfg.ProbeDir
	if dir == "" {
		dir = filepath.Dir(cfg.Executable)
	}
	proc, err := launcher.Start(ctx, workers.LaunchRequest{
		Executable: cfg.Executable, Args: args, WorkingDir: dir,
		EnvAllowlist: cfg.EnvAllowlist,
	})
	if err != nil {
		return nil, nil, err
	}
	stdout, stderr := proc.Stdout(), proc.Stderr()
	_ = proc.Stdin().Close()
	type readResult struct {
		data []byte
		err  error
	}
	read := func(r io.Reader) <-chan readResult {
		ch := make(chan readResult, 1)
		go func() {
			data, err := io.ReadAll(io.LimitReader(r, maxProbeOutput+1))
			ch <- readResult{data: data, err: err}
		}()
		return ch
	}
	outCh, errCh := read(stdout), read(stderr)
	var out, errOut []byte
	for remaining := 2; remaining > 0; remaining-- {
		select {
		case result := <-outCh:
			if result.err != nil || len(result.data) > maxProbeOutput {
				stopProbeProcess(proc, stdout, stderr)
				return nil, nil, errors.New("probe output was unreadable or exceeded its limit")
			}
			out = result.data
			outCh = nil
		case result := <-errCh:
			if result.err != nil || len(result.data) > maxProbeOutput {
				stopProbeProcess(proc, stdout, stderr)
				return nil, nil, errors.New("probe output was unreadable or exceeded its limit")
			}
			errOut = result.data
			errCh = nil
		case <-ctx.Done():
			stopProbeProcess(proc, stdout, stderr)
			return nil, nil, ctx.Err()
		}
	}
	wait := make(chan error, 1)
	go func() { wait <- proc.Wait() }()
	select {
	case err := <-wait:
		if err != nil {
			return nil, nil, errors.New("probe command exited unsuccessfully")
		}
	case <-ctx.Done():
		_ = proc.Kill()
		_ = stdout.Close()
		_ = stderr.Close()
		timer := time.NewTimer(probeTeardownTimeout)
		defer timer.Stop()
		select {
		case <-wait:
		case <-timer.C:
		}
		return nil, nil, ctx.Err()
	}
	return out, errOut, nil
}

func stopProbeProcess(proc workers.Process, stdout, stderr io.Closer) {
	_ = proc.Kill()
	_ = stdout.Close()
	_ = stderr.Close()
	done := make(chan struct{})
	go func() {
		_ = proc.Wait()
		close(done)
	}()
	timer := time.NewTimer(probeTeardownTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func parseVersion(out []byte) (string, bool) {
	version := strings.TrimSpace(string(out))
	if version == "" || len(version) > 128 || strings.ContainsAny(version, "\r\n\t ") {
		return "", false
	}
	for _, r := range version {
		if r < 0x21 || r > 0x7e {
			return "", false
		}
	}
	return version, true
}

// hasConfiguredProviderAuth accepts the plain-text rows printed by
// `opencode auth list`; it never retains or returns credential values.
func hasConfiguredProviderAuth(raw []byte, providers []string) bool {
	if !utf8.Valid(raw) {
		return false
	}
	text, ok := stripANSI(string(raw))
	if !ok {
		return false
	}
	found := make(map[string]bool, len(providers))
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		line = strings.TrimSpace(line)
		line = strings.TrimLeft(line, "│┃◇◆●• ")
		fields := strings.Fields(line)
		for i := 1; i < len(fields); i++ {
			name := normalizeProviderName(strings.Join(fields[:i], " "))
			source := fields[i]
			if !validAuthSource(source) {
				continue
			}
			for _, provider := range providers {
				if name == normalizeProviderName(provider) {
					found[provider] = true
				}
			}
		}
	}
	for _, provider := range providers {
		if !found[provider] {
			return false
		}
	}
	return true
}

func stripANSI(text string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(text); {
		if text[i] == 0x1b {
			if i+2 >= len(text) || text[i+1] != '[' {
				return "", false
			}
			j := i + 2
			for j < len(text) && ((text[j] >= '0' && text[j] <= '9') || text[j] == ';') {
				j++
			}
			if j >= len(text) || text[j] != 'm' {
				return "", false
			}
			i = j + 1
			continue
		}
		if text[i] < 0x20 && text[i] != '\n' && text[i] != '\r' && text[i] != '\t' {
			return "", false
		}
		out.WriteByte(text[i])
		i++
	}
	return out.String(), true
}

func normalizeProviderName(name string) string {
	var normalized strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			normalized.WriteRune(r)
		}
	}
	return normalized.String()
}

func validAuthSource(source string) bool {
	switch source {
	case "api", "oauth", "wellknown":
		return true
	}
	if source == "" || source[0] < 'A' || source[0] > 'Z' {
		return false
	}
	for i := 1; i < len(source); i++ {
		if (source[i] < 'A' || source[i] > 'Z') &&
			(source[i] < '0' || source[i] > '9') && source[i] != '_' {
			return false
		}
	}
	return true
}

type modelConfigurator interface {
	SetSessionConfigOption(context.Context, acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error)
}

func configureModel(ctx context.Context, conn modelConfigurator, sessionID acpsdk.SessionId, model string) error {
	if model == "" {
		return providerError(workers.ErrCapabilityUnsupported, "OpenCode requires an explicitly selected model", nil)
	}
	response, err := conn.SetSessionConfigOption(ctx, acpsdk.SetSessionConfigOptionRequest{
		ValueId: &acpsdk.SetSessionConfigOptionValueId{
			SessionId: sessionID, ConfigId: "model", Value: acpsdk.SessionConfigValueId(model),
		},
	})
	if err != nil {
		return providerError(workers.ErrCapabilityUnsupported, "OpenCode could not select the configured model", err)
	}
	for _, option := range response.ConfigOptions {
		if option.Select != nil && option.Select.Id == "model" && string(option.Select.CurrentValue) == model {
			return nil
		}
	}
	return providerError(workers.ErrCapabilityUnsupported, "OpenCode did not confirm the requested model selection", nil)
}

func classifyProbeError(err error, diagnostic string, kind workers.ErrorKind) *workers.Error {
	if errors.Is(err, context.Canceled) {
		kind = workers.ErrCancelled
	} else if errors.Is(err, context.DeadlineExceeded) {
		kind = workers.ErrStartupTimeout
	}
	return providerError(kind, diagnostic, err)
}

func providerError(kind workers.ErrorKind, diagnostic string, cause error) *workers.Error {
	return &workers.Error{
		Kind: kind, Provider: workers.ProviderOpenCode, Transport: Transport,
		Diagnostic: diagnostic, Cause: cause,
	}
}
