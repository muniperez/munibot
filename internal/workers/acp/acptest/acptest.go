// Package acptest provides a deterministic in-process ACP agent and a
// workers.Launcher that connects it to the ACP adapter over in-memory pipes.
// It never runs a provider CLI, uses the network, or needs credentials, so
// provider adapters built on package acp can reuse it for offline tests.
package acptest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

// CodeSessionNotFound is returned by the fake agent for unknown sessions.
const CodeSessionNotFound = -32002

// TurnFunc scripts one prompt turn. Return a PromptResponse or an error (an
// *acpsdk.RequestError is sent to the client as is).
type TurnFunc func(*Turn) (acpsdk.PromptResponse, error)

// Options configures the fake agent. The zero value is a ready agent that
// reports version "1.0.0", supports neither resume nor load, and ends each
// turn successfully.
type Options struct {
	AgentName       string
	AgentVersion    string
	ProtocolVersion int
	Resume          bool
	Load            bool

	// Missing makes the launcher report a missing executable.
	Missing bool
	// InitializeHang never answers initialize; InitializeGarbage writes a
	// malformed line instead of answering.
	InitializeHang    bool
	InitializeGarbage bool
	NewSessionError   *acpsdk.RequestError
	// Stderr is written to the process's stderr at launch.
	Stderr string
	// Replay is sent as an agent message during session/load.
	Replay string
	Turn   TurnFunc

	// RewriteOutput, when set, rewrites each line the agent writes, for
	// malformed-response tests.
	RewriteOutput func(line string) string
	// HoldOutput simulates a descendant that survives the kill and keeps
	// stdout open: Kill leaves the agent running and its pipes open.
	HoldOutput bool
	// NeverExits makes Wait block until Release, simulating an unreapable
	// process.
	NeverExits bool
}

// Peer is a fake ACP CLI installation. Sessions persist across launches so
// resume can be exercised against a fresh process.
type Peer struct {
	opts Options

	mu       sync.Mutex
	sessions map[acpsdk.SessionId]bool
	launches []workers.LaunchRequest
	live     int
	next     int

	release     chan struct{}
	releaseOnce sync.Once
}

var _ workers.Launcher = (*Peer)(nil)

func New(opts Options) *Peer {
	if opts.AgentName == "" {
		opts.AgentName = "fake-acp-agent"
	}
	if opts.AgentVersion == "" {
		opts.AgentVersion = "1.0.0"
	}
	if opts.ProtocolVersion == 0 {
		opts.ProtocolVersion = acpsdk.ProtocolVersionNumber
	}
	if opts.Turn == nil {
		opts.Turn = func(t *Turn) (acpsdk.PromptResponse, error) {
			if err := t.Text("done"); err != nil {
				return acpsdk.PromptResponse{}, err
			}
			return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
		}
	}
	return &Peer{opts: opts, sessions: make(map[acpsdk.SessionId]bool), release: make(chan struct{})}
}

// Sessions reports how many sessions session/new has created.
func (p *Peer) Sessions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.next
}

// Release unblocks Wait on processes held by NeverExits.
func (p *Peer) Release() {
	p.releaseOnce.Do(func() { close(p.release) })
}

// Launches returns copies of every launch request, including failed ones.
func (p *Peer) Launches() []workers.LaunchRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := slices.Clone(p.launches)
	for i := range out {
		out[i].Args = slices.Clone(out[i].Args)
		out[i].EnvAllowlist = slices.Clone(out[i].EnvAllowlist)
	}
	return out
}

// Live reports processes that have been started but not yet exited.
func (p *Peer) Live() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live
}

// Start implements workers.Launcher by running the fake agent in-process.
func (p *Peer) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	p.mu.Lock()
	p.launches = append(p.launches, req)
	p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, &workers.Error{Kind: workers.ErrCancelled, Diagnostic: "launch cancelled", Cause: err}
	}
	if p.opts.Missing {
		return nil, &workers.Error{Kind: workers.ErrProviderUnavailable, Diagnostic: "CLI or workspace is missing or inaccessible"}
	}
	agentCtx, cancel := context.WithCancel(context.Background())
	proc := &process{cancel: cancel, exited: make(chan struct{}), hold: p.opts.HoldOutput}
	if p.opts.NeverExits {
		proc.release = p.release
	}
	proc.stdinR, proc.stdinW = io.Pipe()
	proc.stdoutR, proc.stdoutW = io.Pipe()
	proc.stderrR, proc.stderrW = io.Pipe()
	out := &lockedWriter{w: proc.stdoutW, rewrite: p.opts.RewriteOutput}
	a := &agent{peer: p, ctx: agentCtx, out: out, cancels: make(map[acpsdk.SessionId]context.CancelFunc)}

	p.mu.Lock()
	p.live++
	p.mu.Unlock()
	conn := acpsdk.NewAgentSideConnection(a, out, proc.stdinR)
	conn.SetLogger(slog.New(slog.DiscardHandler))
	a.conn.Store(conn)
	go func() {
		defer func() {
			if !p.opts.HoldOutput {
				_ = proc.stdoutW.Close()
			}
			p.mu.Lock()
			p.live--
			p.mu.Unlock()
			close(proc.exited)
		}()
		var stderr sync.WaitGroup
		stderr.Go(func() {
			if p.opts.Stderr != "" {
				_, _ = io.WriteString(proc.stderrW, p.opts.Stderr)
			}
			_ = proc.stderrW.Close()
		})
		select {
		case <-conn.Done():
		case <-agentCtx.Done():
		}
		cancel()
		_ = proc.stderrW.Close()
		stderr.Wait()
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = proc.Kill()
		case <-proc.exited:
		}
	}()
	return proc, nil
}

type process struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader
	stderrW *io.PipeWriter
	cancel  context.CancelFunc
	exited  chan struct{}
	hold    bool
	release chan struct{}
}

var errKilled = errors.New("fake ACP process killed")

func (p *process) Stdin() io.WriteCloser { return p.stdinW }
func (p *process) Stdout() io.ReadCloser { return p.stdoutR }
func (p *process) Stderr() io.ReadCloser { return p.stderrR }

func (p *process) Kill() error {
	if p.hold {
		return nil
	}
	p.cancel()
	_ = p.stdinR.CloseWithError(errKilled)
	_ = p.stdoutW.CloseWithError(errKilled)
	return nil
}

func (p *process) Wait() error {
	<-p.exited
	if p.release != nil {
		<-p.release
	}
	return nil
}

type lockedWriter struct {
	mu      sync.Mutex
	w       io.Writer
	rewrite func(string) string
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rewrite != nil {
		if _, err := io.WriteString(l.w, l.rewrite(string(b))); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return l.w.Write(b)
}

type agent struct {
	peer *Peer
	ctx  context.Context
	out  io.Writer
	conn atomic.Pointer[acpsdk.AgentSideConnection]

	mu      sync.Mutex
	cancels map[acpsdk.SessionId]context.CancelFunc
}

var (
	_ acpsdk.Agent       = (*agent)(nil)
	_ acpsdk.AgentLoader = (*agent)(nil)
)

func (a *agent) Initialize(ctx context.Context, _ acpsdk.InitializeRequest) (acpsdk.InitializeResponse, error) {
	o := a.peer.opts
	if o.InitializeHang || o.InitializeGarbage {
		if o.InitializeGarbage {
			_, _ = io.WriteString(a.out, "this is not an ACP message\n")
		}
		select {
		case <-ctx.Done():
		case <-a.ctx.Done():
		}
		return acpsdk.InitializeResponse{}, acpsdk.NewRequestCancelled(nil)
	}
	caps := acpsdk.AgentCapabilities{LoadSession: o.Load}
	if o.Resume {
		caps.SessionCapabilities.Resume = &acpsdk.SessionResumeCapabilities{}
	}
	return acpsdk.InitializeResponse{
		ProtocolVersion:   acpsdk.ProtocolVersion(o.ProtocolVersion),
		AgentInfo:         &acpsdk.Implementation{Name: o.AgentName, Version: o.AgentVersion},
		AgentCapabilities: caps,
		AuthMethods:       []acpsdk.AuthMethod{},
	}, nil
}

func (a *agent) NewSession(context.Context, acpsdk.NewSessionRequest) (acpsdk.NewSessionResponse, error) {
	if e := a.peer.opts.NewSessionError; e != nil {
		return acpsdk.NewSessionResponse{}, e
	}
	p := a.peer
	p.mu.Lock()
	p.next++
	id := acpsdk.SessionId(fmt.Sprintf("fake-session-%d", p.next))
	p.sessions[id] = true
	p.mu.Unlock()
	return acpsdk.NewSessionResponse{SessionId: id}, nil
}

func (a *agent) known(id acpsdk.SessionId) error {
	a.peer.mu.Lock()
	defer a.peer.mu.Unlock()
	if !a.peer.sessions[id] {
		return acpsdk.NewRequestError(CodeSessionNotFound, "session not found", nil)
	}
	return nil
}

func (a *agent) ResumeSession(_ context.Context, p acpsdk.ResumeSessionRequest) (acpsdk.ResumeSessionResponse, error) {
	if !a.peer.opts.Resume {
		return acpsdk.ResumeSessionResponse{}, acpsdk.NewMethodNotFound("session/resume")
	}
	return acpsdk.ResumeSessionResponse{}, a.known(p.SessionId)
}

func (a *agent) LoadSession(ctx context.Context, p acpsdk.LoadSessionRequest) (acpsdk.LoadSessionResponse, error) {
	if !a.peer.opts.Load {
		return acpsdk.LoadSessionResponse{}, acpsdk.NewMethodNotFound("session/load")
	}
	if err := a.known(p.SessionId); err != nil {
		return acpsdk.LoadSessionResponse{}, err
	}
	if r := a.peer.opts.Replay; r != "" {
		_ = a.conn.Load().SessionUpdate(ctx, acpsdk.SessionNotification{SessionId: p.SessionId, Update: acpsdk.UpdateAgentMessageText(r)})
	}
	return acpsdk.LoadSessionResponse{}, nil
}

func (a *agent) Prompt(ctx context.Context, p acpsdk.PromptRequest) (acpsdk.PromptResponse, error) {
	if err := a.known(p.SessionId); err != nil {
		return acpsdk.PromptResponse{}, err
	}
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	a.mu.Lock()
	a.cancels[p.SessionId] = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.cancels, p.SessionId)
		a.mu.Unlock()
	}()
	return a.peer.opts.Turn(&Turn{Ctx: turnCtx, SessionID: p.SessionId, Prompt: p.Prompt, conn: a.conn.Load(), out: a.out})
}

func (a *agent) Cancel(_ context.Context, n acpsdk.CancelNotification) error {
	a.mu.Lock()
	cancel := a.cancels[n.SessionId]
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (a *agent) Authenticate(context.Context, acpsdk.AuthenticateRequest) (acpsdk.AuthenticateResponse, error) {
	return acpsdk.AuthenticateResponse{}, acpsdk.NewMethodNotFound("authenticate")
}

func (a *agent) Logout(context.Context, acpsdk.LogoutRequest) (acpsdk.LogoutResponse, error) {
	return acpsdk.LogoutResponse{}, acpsdk.NewMethodNotFound("logout")
}

func (a *agent) CloseSession(context.Context, acpsdk.CloseSessionRequest) (acpsdk.CloseSessionResponse, error) {
	return acpsdk.CloseSessionResponse{}, acpsdk.NewMethodNotFound("session/close")
}

func (a *agent) DeleteSession(context.Context, acpsdk.DeleteSessionRequest) (acpsdk.DeleteSessionResponse, error) {
	return acpsdk.DeleteSessionResponse{}, acpsdk.NewMethodNotFound("session/delete")
}

func (a *agent) ListSessions(context.Context, acpsdk.ListSessionsRequest) (acpsdk.ListSessionsResponse, error) {
	return acpsdk.ListSessionsResponse{}, acpsdk.NewMethodNotFound("session/list")
}

func (a *agent) SetSessionConfigOption(context.Context, acpsdk.SetSessionConfigOptionRequest) (acpsdk.SetSessionConfigOptionResponse, error) {
	return acpsdk.SetSessionConfigOptionResponse{}, acpsdk.NewMethodNotFound("session/set_config_option")
}

func (a *agent) SetSessionMode(context.Context, acpsdk.SetSessionModeRequest) (acpsdk.SetSessionModeResponse, error) {
	return acpsdk.SetSessionModeResponse{}, acpsdk.NewMethodNotFound("session/set_mode")
}

// Turn is the scripted agent's view of one prompt turn. Ctx ends when the
// client cancels the turn or the connection closes.
type Turn struct {
	Ctx       context.Context
	SessionID acpsdk.SessionId
	Prompt    []acpsdk.ContentBlock

	conn *acpsdk.AgentSideConnection
	out  io.Writer
}

// Update sends a session/update notification.
func (t *Turn) Update(u acpsdk.SessionUpdate) error {
	return t.conn.SessionUpdate(t.Ctx, acpsdk.SessionNotification{SessionId: t.SessionID, Update: u})
}

// Text streams an agent message chunk.
func (t *Turn) Text(text string) error { return t.Update(acpsdk.UpdateAgentMessageText(text)) }

// RequestPermission asks the client to approve a tool call. Without options
// it offers allow_once, allow_always and reject_once.
func (t *Turn) RequestPermission(call acpsdk.ToolCallUpdate, options ...acpsdk.PermissionOption) (acpsdk.RequestPermissionResponse, error) {
	if len(options) == 0 {
		options = []acpsdk.PermissionOption{
			{OptionId: "allow-once", Name: "Allow once", Kind: acpsdk.PermissionOptionKindAllowOnce},
			{OptionId: "allow-always", Name: "Always allow", Kind: acpsdk.PermissionOptionKindAllowAlways},
			{OptionId: "reject-once", Name: "Reject", Kind: acpsdk.PermissionOptionKindRejectOnce},
		}
	}
	return t.conn.RequestPermission(t.Ctx, acpsdk.RequestPermissionRequest{SessionId: t.SessionID, ToolCall: call, Options: options})
}

// WriteRaw writes a raw line to the agent's stdout, for malformed-output tests.
func (t *Turn) WriteRaw(line string) {
	_, _ = io.WriteString(t.out, line+"\n")
}

// Selected returns the selected option ID, or "" if the request was cancelled.
func Selected(r acpsdk.RequestPermissionResponse) acpsdk.PermissionOptionId {
	if r.Outcome.Selected != nil {
		return r.Outcome.Selected.OptionId
	}
	return ""
}
