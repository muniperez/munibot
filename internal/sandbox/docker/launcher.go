package docker

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/workers"
)

// Launcher starts worker CLI processes inside one sandbox via exec, with
// stdio attached and no shell. Allowlisted environment variables take their
// values from the daemon's environment, as with workers.LocalLauncher; the
// allowlist must contain only non-secret names.
//
// Docker cannot signal an individual exec process, so Kill (and context
// cancellation) kills the whole sandbox container, which also stops any
// descendants the CLI started. A sandbox therefore hosts one worker process
// at a time; create a new sandbox after a kill.
type Launcher struct {
	m  *Manager
	id string
}

var _ workers.Launcher = (*Launcher)(nil)

// hostOnlyEnv names variables describing the daemon's host. They are never
// forwarded, so sandbox processes keep the image's own values (notably PATH,
// which locates the image's pinned CLIs and toolchains).
var hostOnlyEnv = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true,
	"SHELL": true, "PWD": true, "OLDPWD": true, "TMPDIR": true,
}

// Launcher returns a workers.Launcher bound to sandbox id.
func (m *Manager) Launcher(id string) *Launcher { return &Launcher{m: m, id: id} }

// Start implements workers.Launcher. Executable is an absolute container
// path or a bare command name resolved by the image's PATH; WorkingDir is
// an absolute container path and defaults to the workspace mount.
func (l *Launcher) Start(ctx context.Context, req workers.LaunchRequest) (workers.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, &workers.Error{Kind: workers.ErrCancelled, Diagnostic: "launch cancelled", Cause: err}
	}
	if req.Executable == "" || (!path.IsAbs(req.Executable) && strings.Contains(req.Executable, "/")) {
		return nil, &workers.Error{Kind: workers.ErrConfigurationInvalid, Diagnostic: "sandbox launch requires an absolute executable path or a bare command name"}
	}
	dir := req.WorkingDir
	if dir == "" {
		dir = l.m.opts.WorkspaceDir
	}
	if !path.IsAbs(dir) {
		return nil, &workers.Error{Kind: workers.ErrConfigurationInvalid, Diagnostic: "sandbox launch requires an absolute working directory"}
	}
	env := make([]string, 0, len(req.EnvAllowlist))
	seen := make(map[string]bool, len(req.EnvAllowlist))
	for _, name := range req.EnvAllowlist {
		if !envName.MatchString(name) {
			return nil, &workers.Error{Kind: workers.ErrConfigurationInvalid, Diagnostic: "environment allowlist must contain variable names"}
		}
		if !seen[name] && !hostOnlyEnv[name] {
			if value, ok := os.LookupEnv(name); ok {
				env = append(env, name+"="+value)
			}
			seen[name] = true
		}
	}
	execID, hijack, err := l.m.startExec(ctx, l.id, client.ExecCreateOptions{
		User:         l.m.opts.User,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Env:          env,
		WorkingDir:   dir,
		Cmd:          append([]string{req.Executable}, req.Args...),
	})
	if err != nil {
		kind := workers.ErrSessionFailed
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			kind = workers.ErrCancelled
		case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrFailedPrecondition), errors.Is(err, domain.ErrUnavailable):
			kind = workers.ErrProviderUnavailable
		}
		return nil, &workers.Error{Kind: kind, Diagnostic: "start sandboxed CLI process", Cause: err}
	}

	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	p := &process{
		l: l, execID: execID, hijack: hijack,
		stdout: stdoutR, stderr: stderrR,
		copied: make(chan struct{}), done: make(chan struct{}),
	}
	p.stdin = &stdin{h: hijack}
	go func() {
		_, err := stdcopy.StdCopy(stdoutW, stderrW, hijack.Reader)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		stdoutW.CloseWithError(err)
		stderrW.CloseWithError(err)
		close(p.copied)
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Kill()
		case <-p.done:
		}
	}()
	return p, nil
}

type stdin struct {
	h    *client.HijackedResponse
	once sync.Once
	err  error
}

func (s *stdin) Write(b []byte) (int, error) { return s.h.Conn.Write(b) }

// Close half-closes the connection so the process sees EOF on stdin while
// output keeps flowing.
func (s *stdin) Close() error {
	s.once.Do(func() { s.err = s.h.CloseWrite() })
	return s.err
}

type process struct {
	l      *Launcher
	execID string
	hijack *client.HijackedResponse
	stdin  *stdin
	stdout io.ReadCloser
	stderr io.ReadCloser
	copied chan struct{}
	done   chan struct{}

	mu       sync.Mutex
	finished bool
	wait     sync.Once
	waitErr  error
}

func (p *process) Stdin() io.WriteCloser { return p.stdin }
func (p *process) Stdout() io.ReadCloser { return p.stdout }
func (p *process) Stderr() io.ReadCloser { return p.stderr }

// Kill kills the sandbox container; it is idempotent and safe to call
// concurrently with Wait.
func (p *process) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.l.m.kill(ctx, p.l.id); err != nil {
		return &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "kill sandbox container", Cause: err}
	}
	return nil
}

func (p *process) Wait() error {
	p.wait.Do(func() {
		<-p.copied
		p.hijack.Close()
		code, err := p.l.m.execExitCode(context.Background(), p.execID)
		if err != nil {
			// The exit was not confirmed, so the process may still run.
			// Kill the sandbox; if that fails too, leave Kill retryable.
			if killErr := p.Kill(); killErr != nil {
				p.waitErr = &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "sandboxed CLI exit unconfirmed and sandbox kill failed",
					Cause: errors.Join(err, killErr, ErrCleanupUncertain)}
				return
			}
			p.waitErr = &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "read sandboxed CLI exit status; sandbox killed", Cause: err}
		} else if code != 0 {
			p.waitErr = &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "sandboxed CLI process exited unsuccessfully", Cause: &ExitError{Code: code}}
		}
		p.mu.Lock()
		p.finished = true
		close(p.done)
		p.mu.Unlock()
	})
	return p.waitErr
}

// ErrCleanupUncertain is in the error chain when the sandbox could not be
// confirmed stopped: a worker process may still be running. Kill remains
// retryable; callers should report workers.SessionResult.CleanupUncertain
// and reconcile the sandbox.
var ErrCleanupUncertain = errors.New("sandbox cleanup uncertain")

// ExitError reports a non-zero exec exit status.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return "exit status " + strconv.Itoa(e.Code) }
