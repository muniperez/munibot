package acp

import (
	"context"
	"log/slog"
	"sync"

	acpsdk "github.com/coder/acp-go-sdk"
)

var slogDiscard = slog.New(slog.DiscardHandler)

// client is the adapter's ACP client. It advertises no file system or
// terminal capabilities: the agent works in its own sandboxed worktree, and
// the adapter only mediates permissions and observes session updates.
type client struct {
	mu        sync.Mutex
	session   *session
	id        acpsdk.SessionId
	replaying bool
}

var _ acpsdk.Client = (*client)(nil)

func (c *client) bind(s *session, id acpsdk.SessionId, replaying bool) {
	c.mu.Lock()
	c.session, c.id, c.replaying = s, id, replaying
	c.mu.Unlock()
}

func (c *client) setReplaying(replaying bool) {
	c.mu.Lock()
	c.replaying = replaying
	c.mu.Unlock()
}

// target returns the bound session for messages addressed to it. Messages for
// other sessions, before binding, or during a session/load history replay are
// not part of this attempt's output.
func (c *client) target(id acpsdk.SessionId) *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.session == nil || id != c.id || c.replaying {
		return nil
	}
	return c.session
}

func (c *client) SessionUpdate(_ context.Context, n acpsdk.SessionNotification) error {
	if s := c.target(n.SessionId); s != nil {
		s.handleUpdate(n.Update)
	}
	return nil
}

func (c *client) RequestPermission(ctx context.Context, p acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	s := c.target(p.SessionId)
	if s == nil {
		return acpsdk.RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeCancelled()}, nil
	}
	return s.requestPermission(ctx, p), nil
}

func (c *client) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}

func (c *client) CreateElicitation(context.Context, acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	return acpsdk.CreateElicitationResponse{}, acpsdk.NewMethodNotFound("elicitation/create")
}

func (c *client) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound("fs/read_text_file")
}

func (c *client) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound("fs/write_text_file")
}

func (c *client) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound("terminal/create")
}

func (c *client) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound("terminal/kill")
}

func (c *client) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound("terminal/output")
}

func (c *client) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound("terminal/release")
}

func (c *client) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound("terminal/wait_for_exit")
}
