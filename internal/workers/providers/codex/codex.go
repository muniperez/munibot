// Package codex adapts the Codex CLI's documented non-interactive exec mode.
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

const (
	Transport          workers.Transport = "codex-exec"
	adapterVersion                       = "0.1.0"
	VerifiedCLIVersion                   = "0.172.0"
	probeArgs                            = "__munibot_codex_probe__"
)

var (
	versionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	modelPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

// Config selects one installed Codex CLI and account. CLIVersion must be the
// pinned release; transport verification remains unset until a live smoke.
type Config struct {
	Executable    string
	CLIVersion    string
	CredentialRef workers.CredentialRef
	Launcher      workers.Launcher
	ProbeDir      string
	EnvAllowlist  []string
	SessionIDKey  []byte
	Models        []workers.ModelCapability
	// Home is the account's isolated CODEX_HOME. When set, every probe and
	// session runs with CODEX_HOME=Home (through env(1)) and the variable is
	// never taken from the launcher's environment.
	Home string
	// CredentialDir, when set, is a (typically read-only) directory in the
	// launcher's filesystem holding the account's stored login. Each launch
	// first copies its auth.json, when it is a regular file, into Home, which
	// must then be writable and differ from CredentialDir.
	CredentialDir string
	// WriteBackDir, with CredentialDir, is the daemon-side account directory
	// behind CredentialDir. After each session, the session's auth.json is
	// read back through the launcher and, when it is a regular file, at most
	// maxAuthBytes, a JSON object and changed, atomically replaces
	// WriteBackDir/auth.json, so a refreshed ChatGPT login persists.
	WriteBackDir string
	// ContainerSandbox reports that Launcher runs Codex inside an external
	// sandbox (a MuniBot Docker container) that is the isolation boundary.
	// Codex's own bubblewrap sandbox cannot create namespaces in an
	// unprivileged container, so sessions then run with
	// --sandbox danger-full-access; otherwise they use workspace-write. It
	// is rejected with a nil or local launcher.
	ContainerSandbox bool
	// SessionLock, when set, serializes this account's sessions (probes are
	// not serialized). Share one lock among every adapter for the same
	// account, so concurrent sessions cannot race to refresh and rotate a
	// ChatGPT login's tokens.
	SessionLock *AccountLock
	// CleanupUncertain reports whether a session process's Wait error means
	// the process may still be running (for example
	// docker.ErrCleanupUncertain). The session lock stays held until such a
	// process is confirmed stopped by a later successful Kill.
	CleanupUncertain func(error) bool
	// Verification records the operator's attestation of a live smoke run of
	// CLIVersion with this adapter. While zero, the registry will not select
	// this worker.
	Verification Verification
	Logger       *slog.Logger
}

// Verification is the evidence from a live smoke run of an exact CLI release.
type Verification struct {
	At          time.Time
	TestedRange string
}

// New configures a Codex headless worker. The version and authentication probe
// uses the documented `codex --version` and `codex login status` commands.
func New(cfg Config) (*headless.Worker, error) {
	if cfg.CLIVersion != VerifiedCLIVersion {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "pin the supported Codex CLI version " + VerifiedCLIVersion,
		}
	}
	if cfg.CredentialRef == "" {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "configure an opaque Codex account reference",
		}
	}
	env := append([]string(nil), cfg.EnvAllowlist...)
	if cfg.Home != "" {
		if !filepath.IsAbs(cfg.Home) || filepath.Clean(cfg.Home) != cfg.Home || cfg.Home == "/" {
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "Codex home must be a clean absolute directory dedicated to the account",
			}
		}
		env = slices.DeleteFunc(env, func(n string) bool { return n == "CODEX_HOME" })
	} else if len(env) == 0 {
		env = []string{"CODEX_HOME"}
	}
	if cfg.Home == "" && !slices.Contains(env, "CODEX_HOME") {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "allowlist CODEX_HOME for an isolated Codex account",
		}
	}
	for _, name := range env {
		if name == "CODEX_API_KEY" || name == "OPENAI_API_KEY" {
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "API-key environment credentials are not supported; store the key in the isolated Codex home with `codex login --with-api-key`",
			}
		}
	}
	sandboxMode := "workspace-write"
	if cfg.ContainerSandbox {
		switch cfg.Launcher.(type) {
		case nil, workers.LocalLauncher, *workers.LocalLauncher:
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "Codex full access requires a sandbox launcher",
			}
		}
		sandboxMode = "danger-full-access"
	}
	if cfg.CredentialDir != "" || cfg.WriteBackDir != "" {
		if cfg.Home == "" || cfg.CredentialDir == "" || !filepath.IsAbs(cfg.CredentialDir) || filepath.Clean(cfg.CredentialDir) != cfg.CredentialDir ||
			cfg.CredentialDir == cfg.Home || cfg.WriteBackDir != "" && (!filepath.IsAbs(cfg.WriteBackDir) || filepath.Clean(cfg.WriteBackDir) != cfg.WriteBackDir) {
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "Codex credential directories must be clean absolute paths, used with a separate home",
			}
		}
	}
	models, err := cloneModels(cfg.Models)
	if err != nil {
		return nil, err
	}
	var launcher workers.Launcher = cfg.Launcher
	if launcher == nil {
		launcher = workers.LocalLauncher{}
	}
	if cfg.Home != "" {
		log := cfg.Logger
		if log == nil {
			log = slog.New(slog.DiscardHandler)
		}
		launcher = homeLauncher{next: launcher, executable: cfg.Executable, home: cfg.Home, credDir: cfg.CredentialDir, writeBack: cfg.WriteBackDir, log: log}
	}
	return headless.New(headless.Spec{
		Provider:      workers.ProviderCodex,
		Transport:     Transport,
		CredentialRef: cfg.CredentialRef,
		Executable:    cfg.Executable,
		Launcher:      probeLauncher{next: launcher, allowedEnv: env, home: cfg.Home != "", lock: cfg.SessionLock, uncertain: cfg.CleanupUncertain},
		ProbeDir:      cfg.ProbeDir,
		EnvAllowlist:  env,
		ProbeArgs:     []string{probeArgs},
		ParseProbe: func(out headless.ProbeOutput) (headless.ProbeResult, error) {
			result, err := parseProbe(out)
			if err == nil {
				result.Models = models
			}
			return result, err
		},
		AcceptVersion: func(version string) bool { return version == cfg.CLIVersion },
		BuildCommand: func(req headless.CommandRequest) (headless.Command, error) {
			return buildCommand(req, sandboxMode)
		},
		NewParser:      func() headless.Parser { return headless.NewJSONLParser(codexMapper) },
		SupportsResume: len(cfg.SessionIDKey) >= 32,
		SessionIDKey:   append([]byte(nil), cfg.SessionIDKey...),
		Features: map[workers.Feature]workers.Support{
			workers.FeaturePermissionRequests: workers.Unsupported,
			workers.FeaturePermissionPause:    workers.Unsupported,
			workers.FeatureResume:             resumeSupport(cfg.SessionIDKey),
			workers.FeatureUsage:              workers.Supported,
			workers.FeatureQuota:              workers.Unknown,
			workers.FeatureRateLimit:          workers.Unknown,
			workers.FeatureToolControls:       workers.Unknown,
			workers.FeatureSandboxControls:    workers.Supported,
		},
		Events: map[workers.EventKind]workers.Support{
			workers.EventAssistantMessage: workers.Supported,
			workers.EventProgress:         workers.Supported,
			workers.EventToolActivity:     workers.Supported,
			workers.EventUsage:            workers.Supported,
			workers.EventQuota:            workers.Unknown,
			workers.EventRateLimited:      workers.Unknown,
		},
		UsageSignals:      []workers.SignalCapability{{Unit: "tokens", Source: "Codex CLI JSONL turn.completed event"}},
		ControlLimits:     controlLimits(cfg.ContainerSandbox),
		ResumeNote:        resumeNote(cfg.SessionIDKey),
		AdapterVersion:    adapterVersion,
		TestedRange:       cfg.Verification.TestedRange,
		VerifiedAt:        cfg.Verification.At,
		CancellationBound: 2 * time.Second,
		Logger:            cfg.Logger,
	})
}

func cloneModels(models []workers.ModelCapability) ([]workers.ModelCapability, error) {
	out := make([]workers.ModelCapability, len(models))
	for i, model := range models {
		if !modelPattern.MatchString(model.ID) {
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "configured Codex model ID is invalid",
			}
		}
		out[i] = model
		out[i].Authoritative = false
		out[i].Aliases = append([]string(nil), model.Aliases...)
		for _, alias := range model.Aliases {
			if !modelPattern.MatchString(alias) {
				return nil, &workers.Error{
					Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
					Transport: Transport, Diagnostic: "configured Codex model alias is invalid",
				}
			}
		}
	}
	return out, nil
}

func controlLimits(container bool) string {
	if container {
		return "Non-interactive mode does not mediate permission requests; execution uses never approval and danger-full-access inside the MuniBot sandbox container, which is the isolation boundary."
	}
	return "Non-interactive mode does not mediate permission requests; execution uses the workspace-write sandbox and never approval."
}

func resumeSupport(key []byte) workers.Support {
	if len(key) >= 32 {
		return workers.Supported
	}
	return workers.Unsupported
}

func resumeNote(key []byte) string {
	if len(key) >= 32 {
		return "Resume uses the native thread ID and requires the same isolated CODEX_HOME and worktree; session references are sealed with the configured session key."
	}
	return "Codex resume requires an operator-held session ID key of at least 32 bytes; without it, resume is disabled."
}

type probeStatus struct {
	Version       string `json:"version"`
	Authenticated *bool  `json:"authenticated"`
}

func parseProbe(out headless.ProbeOutput) (headless.ProbeResult, error) {
	if out.Err != nil {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex authentication and version probe failed", Cause: out.Err,
		}
	}
	var status probeStatus
	if err := json.Unmarshal(bytes.TrimSpace(out.Stdout), &status); err != nil ||
		status.Version == "" || status.Authenticated == nil {
		if err == nil {
			err = errors.New("probe response omitted required fields")
		}
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex version and authentication could not be verified",
			Cause: fmt.Errorf("decode Codex probe response: %w", err),
		}
	}
	if !*status.Authenticated {
		return headless.ProbeResult{}, &workers.Error{
			Kind: workers.ErrAuthenticationRequired, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex is not authenticated for the configured account",
		}
	}
	return headless.ProbeResult{CLIVersion: status.Version, Authentication: workers.Supported}, nil
}

// probeLauncher combines Codex's separate version and login-status commands
// into the single probe interface expected by the provider-neutral adapter.
type probeLauncher struct {
	next       workers.Launcher
	allowedEnv []string
	// home reports that the next launcher sets CODEX_HOME itself.
	home bool
	// lock serializes session (non-probe) launches; nil does not.
	lock      *AccountLock
	uncertain func(error) bool
}

func (l probeLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if l.home {
		req.EnvAllowlist = slices.DeleteFunc(slices.Clone(req.EnvAllowlist), func(n string) bool { return n == "CODEX_HOME" })
	} else if !slices.Contains(req.EnvAllowlist, "CODEX_HOME") {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex process must use an explicitly configured CODEX_HOME",
		}
	}
	for _, name := range req.EnvAllowlist {
		if !slices.Contains(l.allowedEnv, name) {
			return nil, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "Codex request includes an environment variable outside the configured allowlist",
			}
		}
	}
	if len(req.Args) != 1 || req.Args[0] != probeArgs {
		return l.lock.start(ctx, l.next, req, l.uncertain)
	}
	versionReq := req
	versionReq.Args = []string{"--version"}
	versionOut, err := captureProbe(ctx, l.next, versionReq)
	if err != nil {
		return nil, err
	}
	version, ok := parseVersion(versionOut.text())
	if !ok || versionOut.waitErr != nil {
		return nil, &workers.Error{
			Kind: workers.ErrProviderUnavailable, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex CLI version could not be verified",
			Cause: versionOut.waitErr,
		}
	}
	authReq := req
	authReq.Args = []string{"login", "status"}
	authOut, err := captureProbe(ctx, l.next, authReq)
	if err != nil {
		return nil, err
	}
	authenticated := authOut.waitErr == nil && isStoredLogin(authOut.text())
	data, err := json.Marshal(probeStatus{Version: version, Authenticated: &authenticated})
	if err != nil {
		return nil, fmt.Errorf("encode Codex probe result: %w", err)
	}
	return &probeProcess{
		stdin:  probeStdin{},
		stdout: io.NopCloser(bytes.NewReader(data)),
		stderr: io.NopCloser(bytes.NewReader(nil)),
	}, nil
}

// isStoredLogin accepts the login modes `codex login status` reports for a
// login stored in CODEX_HOME: a ChatGPT login, or an API key saved with
// `codex login --with-api-key` ("Logged in using an API key" or, in newer
// releases, "API key configured").
func isStoredLogin(output string) bool {
	mode := strings.ToLower(strings.TrimSpace(output))
	if strings.Contains(mode, "not logged in") {
		return false
	}
	return strings.Contains(mode, "logged in using chatgpt") ||
		strings.Contains(mode, "api key") && (strings.Contains(mode, "logged in") || strings.Contains(mode, "configured"))
}

type probeCapture struct {
	stdout  string
	stderr  string
	waitErr error
}

func (c probeCapture) text() string { return c.stdout + "\n" + c.stderr }

func captureProbe(ctx context.Context, launcher workers.Launcher, req workers.LaunchRequest) (probeCapture, error) {
	proc, err := launcher.Start(ctx, req)
	if err != nil {
		return probeCapture{}, err
	}
	_ = proc.Stdin().Close()
	var stdout, stderr boundedCapture
	var wg sync.WaitGroup
	for _, pair := range []struct {
		reader io.Reader
		writer io.Writer
	}{{proc.Stdout(), &stdout}, {proc.Stderr(), &stderr}} {
		wg.Add(1)
		go func(reader io.Reader, writer io.Writer) {
			defer wg.Done()
			_, _ = io.Copy(writer, reader)
		}(pair.reader, pair.writer)
	}
	wg.Wait()
	waitErr := proc.Wait()
	if err := ctx.Err(); err != nil {
		_ = proc.Kill()
		return probeCapture{}, err
	}
	return probeCapture{stdout: stdout.String(), stderr: stderr.String(), waitErr: waitErr}, nil
}

type boundedCapture struct{ bytes.Buffer }

func (b *boundedCapture) Write(p []byte) (int, error) {
	const limit = 64 << 10
	if room := limit - b.Len(); room > 0 {
		_, _ = b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *boundedCapture) String() string { return b.Buffer.String() }

func parseVersion(output string) (string, bool) {
	for _, field := range strings.Fields(output) {
		field = strings.TrimPrefix(field, "v")
		if versionPattern.MatchString(field) {
			return field, true
		}
	}
	return "", false
}

type probeProcess struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
}

type probeStdin struct{}

func (probeStdin) Write(p []byte) (int, error) { return len(p), nil }
func (probeStdin) Close() error                { return nil }

func (p *probeProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *probeProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *probeProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *probeProcess) Kill() error           { return nil }
func (p *probeProcess) Wait() error           { return nil }

func buildCommand(req headless.CommandRequest, sandboxMode string) (headless.Command, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if len(req.AcceptanceCriteria) > 0 {
		prompt += "\n\nAcceptance criteria:\n"
		for _, criterion := range req.AcceptanceCriteria {
			prompt += "- " + strings.TrimSpace(criterion) + "\n"
		}
	}
	if prompt == "" {
		return headless.Command{}, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "Codex task prompt is empty",
		}
	}
	args := []string{"exec", "--json", "--sandbox", sandboxMode, "-c", `approval_policy="never"`}
	if req.Model != "" {
		if !modelPattern.MatchString(req.Model) {
			return headless.Command{}, &workers.Error{
				Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
				Transport: Transport, Diagnostic: "Codex model name contains unsupported characters",
			}
		}
		args = append(args, "--model="+req.Model)
	}
	if req.Resume != nil {
		args = append(args, "resume", string(req.Resume.ID), "-")
	} else {
		args = append(args, "-")
	}
	return headless.Command{Args: args, Stdin: []byte(prompt + "\n")}, nil
}

type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Message  string `json:"message"`
	Item     struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		InputTokens  *int64 `json:"input_tokens"`
		OutputTokens *int64 `json:"output_tokens"`
	} `json:"usage"`
}

func codexMapper(raw json.RawMessage) ([]headless.Item, error) {
	var line codexEvent
	if err := json.Unmarshal(raw, &line); err != nil {
		return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "Codex JSONL event has invalid fields", Cause: err}
	}
	switch line.Type {
	case "thread.started":
		if line.ThreadID == "" {
			return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "Codex thread event omitted its ID"}
		}
		return []headless.Item{{SessionID: line.ThreadID}}, nil
	case "turn.started":
		return []headless.Item{{Event: workers.Event{Kind: workers.EventProgress, Text: "Codex turn started"}}}, nil
	case "item.started":
		if line.Item.Type == "command_execution" {
			return []headless.Item{{Event: workers.Event{
				Kind: workers.EventToolActivity, Tool: &workers.ToolActivity{Name: "command_execution"},
			}}}, nil
		}
	case "item.completed":
		if line.Item.Type == "agent_message" && line.Item.Text != "" {
			return []headless.Item{{Event: workers.Event{Kind: workers.EventAssistantMessage, Text: line.Item.Text}}}, nil
		}
	case "turn.completed":
		items := usageItems(line.Usage)
		return append(items, headless.Item{Finish: &workers.SessionResult{Outcome: workers.OutcomeSuccess}}), nil
	case "turn.failed", "error":
		message := line.Message
		if line.Error != nil && line.Error.Message != "" {
			message = line.Error.Message
		}
		failure := headless.ClassifyText(headless.DefaultRules, message)
		if failure == nil {
			failure = &workers.Error{
				Kind: workers.ErrSessionFailed, Diagnostic: "Codex reported a failed turn",
			}
		}
		failure.Provider, failure.Transport = workers.ProviderCodex, Transport
		return []headless.Item{{Finish: &workers.SessionResult{
			Outcome: workers.OutcomeFailed,
			Error:   failure,
		}}}, nil
	}
	return nil, nil
}

func usageItems(usage *struct {
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
}) []headless.Item {
	if usage == nil || usage.InputTokens == nil && usage.OutputTokens == nil {
		return nil
	}
	return []headless.Item{{Event: workers.Event{
		Kind: workers.EventUsage,
		Usage: &workers.Usage{
			Input: usage.InputTokens, Output: usage.OutputTokens,
			Unit: "tokens", Source: workers.SourceProvider,
		},
	}}}
}

// homeLauncher runs the pinned CLI as `env CODEX_HOME=<home> <cli> ...`,
// seeding home from credDir first when set.
type homeLauncher struct {
	next       workers.Launcher
	executable string
	home       string
	credDir    string
	writeBack  string
	log        *slog.Logger
}

const (
	envBinary   = "/usr/bin/env"
	shellBinary = "/bin/sh"
	// maxAuthBytes bounds the auth.json read back from a session.
	maxAuthBytes = 32 << 10
)

// seedAuth copies "$1/auth.json" into CODEX_HOME when it is a regular file
// (never through a symlink), then runs the CLI. Paths are arguments, never
// interpolated into the script.
const seedAuth = `set -e; umask 077; mkdir -p "$CODEX_HOME"; ` +
	`if [ -f "$1/auth.json" ] && [ ! -L "$1/auth.json" ]; then rm -f "$CODEX_HOME/auth.json"; cat "$1/auth.json" > "$CODEX_HOME/auth.json"; fi; ` +
	`shift; exec "$@"`

// readAuth prints CODEX_HOME/auth.json, up to one byte over the cap, only
// when it is a regular file and not a symlink.
var readAuth = `f="$CODEX_HOME/auth.json"; if [ -f "$f" ] && [ ! -L "$f" ]; then exec head -c ` +
	strconv.Itoa(maxAuthBytes+1) + ` -- "$f"; fi; exit 3`

func (l homeLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if req.Executable != l.executable {
		return nil, &workers.Error{
			Kind: workers.ErrConfigurationInvalid, Provider: workers.ProviderCodex,
			Transport: Transport, Diagnostic: "launch executable is not the pinned Codex CLI",
		}
	}
	session := len(req.Args) > 0 && req.Args[0] == "exec"
	req.EnvAllowlist = slices.DeleteFunc(slices.Clone(req.EnvAllowlist), func(n string) bool { return n == "CODEX_HOME" })
	cli := append([]string{l.executable}, req.Args...)
	prefix := []string{"CODEX_HOME=" + l.home}
	if l.credDir != "" {
		prefix = append(prefix, shellBinary, "-c", seedAuth, "codex-seed", l.credDir)
	}
	req.Args = append(prefix, cli...)
	req.Executable = envBinary
	proc, err := l.next.Start(ctx, req)
	if err != nil || !session || l.writeBack == "" {
		return proc, err
	}
	return &writeBackProcess{Process: proc, l: l, dir: req.WorkingDir}, nil
}

// writeBackProcess persists the session's refreshed login once the CLI has
// exited, before the caller (and the session lock) sees the exit.
type writeBackProcess struct {
	workers.Process
	l    homeLauncher
	dir  string
	once sync.Once
}

func (p *writeBackProcess) Wait() error {
	err := p.Process.Wait()
	p.once.Do(func() {
		if wbErr := p.l.persistAuth(p.dir); wbErr != nil {
			p.l.log.Warn("Codex login was not written back", slog.Any("error", wbErr))
		}
	})
	return err
}

func (l homeLauncher) persistAuth(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := captureProbe(ctx, l.next, workers.LaunchRequest{
		Executable: envBinary, WorkingDir: dir,
		Args: []string{"CODEX_HOME=" + l.home, shellBinary, "-c", readAuth, "codex-auth"},
	})
	if err != nil {
		return err
	}
	if out.waitErr != nil {
		return fmt.Errorf("read session auth.json: %w", out.waitErr)
	}
	return writeAuth(l.writeBack, []byte(out.stdout))
}

// writeAuth atomically replaces dir/auth.json with data when data is a
// bounded JSON object that differs from the current regular file. It never
// writes through a symlink.
func writeAuth(dir string, data []byte) error {
	if len(data) == 0 || len(data) > maxAuthBytes {
		return fmt.Errorf("session auth.json is empty or over %d bytes", maxAuthBytes)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("session auth.json is not a JSON object: %w", err)
	}
	target := filepath.Join(dir, "auth.json")
	if fi, err := os.Lstat(target); err == nil {
		if !fi.Mode().IsRegular() {
			return errors.New("account auth.json is not a regular file")
		}
		if cur, err := os.ReadFile(target); err == nil && bytes.Equal(cur, data) {
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".auth.json-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// AccountLock serializes the sessions of one Codex account. The zero value is
// not usable; create it with NewAccountLock.
type AccountLock struct{ ch chan struct{} }

// NewAccountLock returns an unlocked AccountLock.
func NewAccountLock() *AccountLock { return &AccountLock{ch: make(chan struct{}, 1)} }

// start holds the lock from launch until the process is confirmed stopped.
// Waiting for the lock is bounded by ctx.
func (l *AccountLock) start(ctx context.Context, next workers.Launcher, req workers.LaunchRequest, uncertain func(error) bool) (workers.Process, error) {
	if l == nil {
		return next.Start(ctx, req)
	}
	select {
	case l.ch <- struct{}{}:
	case <-ctx.Done():
		return nil, &workers.Error{
			Kind: workers.ErrCancelled, Provider: workers.ProviderCodex, Transport: Transport,
			Diagnostic: "cancelled while waiting for the account's running Codex session", Cause: ctx.Err(),
		}
	}
	proc, err := next.Start(ctx, req)
	if err != nil {
		<-l.ch
		return nil, err
	}
	return &lockedProcess{Process: proc, lock: l, isUncertain: uncertain, held: true}, nil
}

// lockedProcess releases the account lock once Wait confirms the process
// exited. When the exit is uncertain (Wait's error is classified uncertain,
// or Wait failed after a failed Kill), the lock stays held until a later
// Kill succeeds; otherwise until the daemon restarts and recovery
// reconciles the sandbox.
type lockedProcess struct {
	workers.Process
	lock        *AccountLock
	isUncertain func(error) bool

	mu                                  sync.Mutex
	held, waited, uncertain, killFailed bool
}

func (p *lockedProcess) Kill() error {
	err := p.Process.Kill()
	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.killFailed = true
		return err
	}
	if p.waited && p.uncertain {
		p.uncertain = false
		p.releaseLocked()
	}
	return nil
}

func (p *lockedProcess) Wait() error {
	err := p.Process.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waited {
		return err
	}
	p.waited = true
	p.uncertain = err != nil && (p.killFailed || p.isUncertain != nil && p.isUncertain(err))
	if !p.uncertain {
		p.releaseLocked()
	}
	return err
}

func (p *lockedProcess) releaseLocked() {
	if p.held {
		p.held = false
		<-p.lock.ch
	}
}
