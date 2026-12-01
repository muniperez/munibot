package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const defaultMaxOutput = 1 << 20

// Exec runs a trusted command in a running sandbox and returns its bounded,
// combined stdout/stderr. Docker cannot signal an individual exec process,
// so when the timeout elapses or ctx ends before the command exits, the
// whole sandbox is killed to guarantee nothing keeps running; create a new
// sandbox afterwards.
func (m *Manager) Exec(ctx context.Context, id string, spec ports.ExecSpec) (ports.ExecResult, error) {
	if len(spec.Argv) == 0 || spec.Argv[0] == "" {
		return ports.ExecResult{}, fmt.Errorf("exec argv is required: %w", domain.ErrInvalid)
	}
	dir := spec.Dir
	if dir == "" {
		dir = m.opts.WorkspaceDir
	}
	if !path.IsAbs(dir) {
		return ports.ExecResult{}, fmt.Errorf("exec directory must be absolute: %w", domain.ErrInvalid)
	}
	env := make([]string, 0, len(spec.Env))
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		if !envName.MatchString(k) {
			return ports.ExecResult{}, fmt.Errorf("exec environment name %q: %w", k, domain.ErrInvalid)
		}
		env = append(env, k+"="+spec.Env[k])
	}
	limit := spec.MaxOutputBytes
	if limit <= 0 {
		limit = defaultMaxOutput
	}

	runCtx := ctx
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}
	start := time.Now()
	execID, hijack, err := m.startExec(runCtx, id, client.ExecCreateOptions{
		User:         m.opts.User,
		AttachStdout: true,
		AttachStderr: true,
		Env:          env,
		WorkingDir:   dir,
		Cmd:          slices.Clone(spec.Argv),
	})
	if err != nil {
		return ports.ExecResult{}, err
	}
	defer hijack.Close()

	out := &limitedBuffer{max: limit}
	copied := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(out, out, hijack.Reader)
		copied <- err
	}()

	var result ports.ExecResult
	select {
	case err := <-copied:
		if err != nil {
			return ports.ExecResult{}, engineErr("read exec output", err)
		}
		code, err := m.execExitCode(ctx, execID)
		if err != nil {
			return ports.ExecResult{}, err
		}
		result.ExitCode = code
	case <-runCtx.Done():
		hijack.Close()
		<-copied
		if err := m.kill(context.WithoutCancel(ctx), id); err != nil {
			m.opts.Logger.Error("kill sandbox after exec deadline", "sandbox", id, "error", err)
		}
		if ctx.Err() != nil {
			return ports.ExecResult{}, fmt.Errorf("sandbox exec: %w", ctx.Err())
		}
		m.opts.Logger.Warn("sandbox exec timed out; sandbox killed", "sandbox", id)
		result.TimedOut = true
		result.ExitCode = -1
	}
	result.Duration = time.Since(start)
	result.Output, result.Truncated = out.String(), out.truncated
	return result, nil
}

// startExec verifies the sandbox, then creates and starts an exec by
// attaching to it. ctx bounds the attach handshake only; callers own the
// returned connection. If the attach fails the exec may or may not have
// started, so the sandbox is killed rather than left with an unobserved
// process.
func (m *Manager) startExec(ctx context.Context, id string, opts client.ExecCreateOptions) (string, *client.HijackedResponse, error) {
	running, err := m.managedRunning(ctx, id)
	if err != nil {
		return "", nil, err
	}
	if !running {
		return "", nil, fmt.Errorf("sandbox is not running: %w", domain.ErrFailedPrecondition)
	}
	created, err := m.engine.ExecCreate(ctx, id, opts)
	if err != nil {
		return "", nil, engineErr("create sandbox exec", err)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	attached, err := m.engine.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		if killErr := m.kill(context.WithoutCancel(ctx), id); killErr != nil {
			m.opts.Logger.Error("kill sandbox after ambiguous exec start", "sandbox", id, "error", killErr)
			return "", nil, errors.Join(engineErr("attach sandbox exec", err), killErr, ErrCleanupUncertain)
		}
		m.opts.Logger.Warn("sandbox killed after ambiguous exec start", "sandbox", id, "error", err)
		return "", nil, engineErr("attach sandbox exec", err)
	}
	return created.ID, &attached.HijackedResponse, nil
}

// execExitCode waits briefly for the engine to record the exec's exit after
// its output stream closed.
func (m *Manager) execExitCode(ctx context.Context, execID string) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for {
		res, err := m.engine.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return 0, engineErr("inspect sandbox exec", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("wait for sandbox exec exit: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// limitedBuffer keeps the first max bytes and discards the rest, so the
// output stream is always drained.
type limitedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room < len(p) {
		b.truncated = true
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }
