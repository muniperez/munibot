package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

// The headless worker runs one probe command, but Claude Code splits version
// and login state across `--version` and `auth status`. probeLauncher answers
// the single sentinel probe by running both and joining them as JSON.
var probeArgs = []string{"auth", "status", "--json"}

type isolatedLauncher struct {
	next      workers.Launcher
	envPath   string
	configDir string
}

// Start pins every process to the account's config directory and drops
// credential variables that a request's allowlist might name.
func (l isolatedLauncher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	var allow []string
	for _, n := range req.EnvAllowlist {
		if !credentialEnv(n) {
			allow = append(allow, n)
		}
	}
	req.EnvAllowlist = allow
	if !slices.Equal(req.Args, probeArgs) {
		return l.next.Start(ctx, l.wrap(req))
	}
	version, _, err := l.run(ctx, req, []string{"--version"})
	if err != nil {
		return nil, err
	}
	status, statusErr, err := l.run(ctx, req, probeArgs)
	if err != nil {
		return nil, err
	}
	combined, err := json.Marshal(probeDoc{Version: string(bytes.TrimSpace(version)), Status: json.RawMessage(statusOrNull(status))})
	if err != nil {
		return nil, err
	}
	return &bufferedProcess{stdout: combined, waitErr: statusErr}, nil
}

// wrap runs the CLI under env(1) so CLAUDE_CONFIG_DIR and HOME are fixed
// regardless of the host environment. The directory is not a secret.
func (l isolatedLauncher) wrap(req workers.LaunchRequest) workers.LaunchRequest {
	args := []string{"CLAUDE_CONFIG_DIR=" + l.configDir, "HOME=" + l.configDir, req.Executable}
	req.Args = append(args, req.Args...)
	req.Executable = l.envPath
	return req
}

func statusOrNull(b []byte) []byte {
	if b = bytes.TrimSpace(b); json.Valid(b) {
		return b
	}
	return []byte("null")
}

// run executes one command to completion. A non-zero exit is returned as the
// second value, not as a failure to launch: `auth status` exits 1 when logged
// out but still prints its JSON.
func (l isolatedLauncher) run(ctx context.Context, base workers.LaunchRequest, args []string) ([]byte, error, error) {
	base.Args = args
	proc, err := l.next.Start(ctx, l.wrap(base))
	if err != nil {
		return nil, nil, err
	}
	_ = proc.Stdin().Close()
	var out bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(&limitedWriter{w: &out, n: 64 << 10}, proc.Stdout()) }()
	go func() { defer wg.Done(); _, _ = io.Copy(io.Discard, proc.Stderr()) }()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		_ = proc.Kill()
		<-done
	}
	waitErr := proc.Wait()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	return out.Bytes(), waitErr, nil
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		p = p[:l.n]
	}
	l.n -= len(p)
	_, _ = l.w.Write(p)
	return len(p), nil
}

type bufferedProcess struct {
	stdout  []byte
	waitErr error
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func (p *bufferedProcess) Stdin() io.WriteCloser { return nopWriteCloser{io.Discard} }
func (p *bufferedProcess) Stdout() io.ReadCloser { return io.NopCloser(bytes.NewReader(p.stdout)) }
func (p *bufferedProcess) Stderr() io.ReadCloser { return io.NopCloser(bytes.NewReader(nil)) }
func (p *bufferedProcess) Kill() error           { return nil }
func (p *bufferedProcess) Wait() error           { return p.waitErr }

type probeDoc struct {
	Version string          `json:"version"`
	Status  json.RawMessage `json:"status"`
}

type authStatus struct {
	LoggedIn *bool  `json:"loggedIn"`
	Method   string `json:"authMethod"`
	// ConfigDirectory is reported by Claude Code v2.1.268 and later.
	ConfigDirectory string `json:"configDirectory"`
}

// parseProbe requires a version and a positive loggedIn. Anything else fails
// closed as unauthenticated rather than guessing.
func parseProbe(out headless.ProbeOutput, configDir string) (headless.ProbeResult, error) {
	fail := func(kind workers.ErrorKind, diagnostic string, cause error) (headless.ProbeResult, error) {
		return headless.ProbeResult{}, &workers.Error{
			Kind: kind, Provider: workers.ProviderClaudeCode, Transport: Transport, Diagnostic: diagnostic, Cause: cause,
		}
	}
	var doc probeDoc
	if err := json.Unmarshal(bytes.TrimSpace(out.Stdout), &doc); err != nil {
		return fail(workers.ErrProviderUnavailable, "Claude Code probe could not be interpreted", err)
	}
	version := parseVersion(doc.Version)
	if version == "" {
		return fail(workers.ErrProviderUnavailable, "Claude Code version could not be determined", errors.New("unexpected --version output"))
	}
	var st authStatus
	if err := json.Unmarshal(doc.Status, &st); err != nil || st.LoggedIn == nil {
		return fail(workers.ErrAuthenticationRequired, "Claude Code authentication could not be positively verified", out.Err)
	}
	if !*st.LoggedIn || st.Method == "none" {
		return fail(workers.ErrAuthenticationRequired, "Claude Code is not logged in for the configured account", nil)
	}
	if filepath.Clean(st.ConfigDirectory) != configDir || st.ConfigDirectory == "" {
		return fail(workers.ErrAuthenticationRequired, "Claude Code is not using the account's isolated config directory", nil)
	}
	return headless.ProbeResult{CLIVersion: version, Authentication: workers.Supported}, nil
}

// parseVersion extracts "2.1.318" from "2.1.318 (Claude Code)".
func parseVersion(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 || len(f) > 3 || f[0] == "" || f[0][0] < '0' || f[0][0] > '9' {
		return ""
	}
	return f[0]
}
