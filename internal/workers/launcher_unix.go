//go:build unix

package workers

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

func (LocalLauncher) Start(ctx context.Context, req LaunchRequest) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Kind: ErrCancelled, Diagnostic: "launch cancelled", Cause: err}
	}
	if !filepath.IsAbs(req.Executable) || !filepath.IsAbs(req.WorkingDir) {
		return nil, &Error{Kind: ErrConfigurationInvalid, Diagnostic: "local launch requires absolute executable and working directory paths"}
	}
	cmd := exec.Command(req.Executable, req.Args...)
	cmd.Dir = req.WorkingDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = make([]string, 0, len(req.EnvAllowlist))
	seen := make(map[string]bool, len(req.EnvAllowlist))
	for _, name := range req.EnvAllowlist {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return nil, &Error{Kind: ErrConfigurationInvalid, Diagnostic: "environment allowlist must contain variable names"}
		}
		if !seen[name] {
			if value, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			seen[name] = true
		}
	}
	failure := func(kind ErrorKind, diagnostic string, err error) (Process, error) {
		return nil, &Error{Kind: kind, Diagnostic: diagnostic, Cause: err}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return failure(ErrInternalAdapter, "open process stdin", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return failure(ErrInternalAdapter, "open process stdout", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return failure(ErrInternalAdapter, "open process stderr", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return failure(ErrProviderUnavailable, "CLI or workspace is missing or inaccessible", err)
		}
		return failure(ErrSessionFailed, "start local CLI process", err)
	}
	p := &localProcess{cmd: cmd, stdin: stdin, stdout: stdout, stderr: stderr, done: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			_ = p.Kill()
		case <-p.done:
		}
	}()
	return p, nil
}

type localProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
	done   chan struct{}

	mu       sync.Mutex
	finished bool
	wait     sync.Once
	waitErr  error
}

func (p *localProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *localProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *localProcess) Stderr() io.ReadCloser { return p.stderr }

func (p *localProcess) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return nil
	}
	// A negative PID targets the CLI's process group, including child
	// processes that have not detached into a new group or session.
	err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	// Darwin reports EPERM instead of ESRCH when every process left in the
	// group is an unreaped zombie, which means there is nothing to kill. On
	// other systems EPERM can mean a live member we cannot signal.
	if err != nil && !errors.Is(err, syscall.ESRCH) && !(runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM)) {
		return &Error{Kind: ErrSessionFailed, Diagnostic: "terminate local CLI process group", Cause: err}
	}
	return nil
}

func (p *localProcess) Wait() error {
	p.wait.Do(func() {
		if err := p.cmd.Wait(); err != nil {
			p.waitErr = &Error{Kind: ErrSessionFailed, Diagnostic: "local CLI process exited unsuccessfully", Cause: err}
		}
		p.mu.Lock()
		p.finished = true
		close(p.done)
		p.mu.Unlock()
	})
	return p.waitErr
}
