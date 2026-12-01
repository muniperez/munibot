//go:build unix

package console

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/creack/pty"
)

// terminalProcess is a login command attached to a pseudo-terminal. The
// command leads its own session and process group (pty sets Setsid), so
// stop can kill everything it spawned.
type terminalProcess struct {
	cmd  *exec.Cmd
	tty  *os.File
	once sync.Once
}

func startTerminalProcess(c LoginCommand, env []string) (*terminalProcess, error) {
	cmd := exec.Command(c.Executable, c.Args...)
	cmd.Dir = c.Home
	cmd.Env = env
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		return nil, fmt.Errorf("start login command in pty: %w", err)
	}
	return &terminalProcess{cmd: cmd, tty: tty}, nil
}

func (p *terminalProcess) pid() int { return p.cmd.Process.Pid }

func (p *terminalProcess) resize(rows, cols int) error {
	return pty.Setsize(p.tty, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

// stop kills the process group, reaps the leader and closes the pty. The
// leader is reaped only after the group kill so its PID (the group ID)
// cannot be reused in between.
func (p *terminalProcess) stop() {
	p.once.Do(func() {
		if err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			_ = p.cmd.Process.Kill()
		}
		_ = p.tty.Close()
		_ = p.cmd.Wait()
	})
}
