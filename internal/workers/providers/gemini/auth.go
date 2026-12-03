package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

// DefaultProbeTimeout bounds the sign-in check. A cold CLI start can be slow,
// so it is longer than a warm run needs.
const DefaultProbeTimeout = 25 * time.Second

// authRequiredCode is ACP's auth_required error. Gemini CLI returns it from
// session/new when no auth type is selected in settings.json or the selected
// credentials fail to load (docs/providers/gemini.md).
const authRequiredCode = -32000

// maxCheckOutput bounds what the sign-in check reads from the CLI.
const maxCheckOutput = 1 << 20

// verifySession starts the CLI in ACP mode with the isolated home and runs
// initialize and session/new, which is where Gemini loads and checks the
// selected credentials. Success is a positive sign-in; auth_required is a
// signed-out account; anything else (including a timeout) is inconclusive.
// No prompt is sent, so the check has no model cost.
func verifySession(ctx context.Context, launcher homeLauncher, dir string, env []string, timeout time.Duration) (workers.Support, error) {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, err := launcher.Start(ctx, workers.LaunchRequest{
		Executable: launcher.executable, Args: slices.Clone(launchArgs), WorkingDir: dir, EnvAllowlist: env,
	})
	if err != nil {
		return workers.Unknown, errors.New("Gemini sign-in check could not start")
	}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, p.Stderr())
	}()
	defer func() {
		_ = p.Stdin().Close()
		_ = p.Kill()
		_ = p.Stdout().Close()
		_ = p.Stderr().Close()
		<-stderrDone
		_ = p.Wait()
	}()
	conn := acpsdk.NewConnection(func(_ context.Context, method string, _ json.RawMessage) (any, *acpsdk.RequestError) {
		return nil, acpsdk.NewMethodNotFound(method)
	}, p.Stdin(), io.LimitReader(p.Stdout(), maxCheckOutput))
	conn.SetLogger(slog.New(slog.DiscardHandler))
	if _, err := acpsdk.SendRequest[acpsdk.InitializeResponse](conn, ctx, acpsdk.AgentMethodInitialize, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientInfo:      &acpsdk.Implementation{Name: "munibot", Version: acp.AdapterVersion},
	}); err != nil {
		return workers.Unknown, checkFailure(ctx, "Gemini sign-in check: ACP initialize failed")
	}
	_, err = acpsdk.SendRequest[acpsdk.NewSessionResponse](conn, ctx, acpsdk.AgentMethodSessionNew, acpsdk.NewSessionRequest{
		Cwd: dir, McpServers: []acpsdk.McpServer{},
	})
	var re *acpsdk.RequestError
	switch {
	case err == nil:
		return workers.Supported, nil
	case errors.As(err, &re) && re.Code == authRequiredCode:
		return workers.Unsupported, nil
	}
	return workers.Unknown, checkFailure(ctx, "Gemini sign-in check: ACP session/new failed")
}

// checkFailure never wraps agent errors: their text is untrusted and may
// contain credential material.
func checkFailure(ctx context.Context, diagnostic string) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(errors.New(diagnostic), err)
	}
	return errors.New(diagnostic)
}
