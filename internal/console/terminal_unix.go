//go:build unix

package console

import (
	"fmt"
	"os"
	"os/exec"
	"sync"

	"github.com/creack/pty"
)

// terminalProcess is a login command attached to a pseudo-terminal. The
// started process leads its own session and process group (pty sets
// Setsid). How its whole tree is contained and stopped is platform specific:
// see terminalLaunch and terminateTree.
type terminalProcess struct {
	cmd  *exec.Cmd
	tty  *os.File
	once sync.Once
}

func startTerminalProcess(c LoginCommand, env []string) (*terminalProcess, error) {
	exe, args := terminalLaunch(c)
	cmd := exec.Command(exe, args...)
	cmd.Dir = c.Home
	cmd.Env = env
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		return nil, fmt.Errorf("start login command in pty: %w", err)
	}
	return &terminalProcess{cmd: cmd, tty: tty}, nil
}

func (p *terminalProcess) pid() int { return p.cmd.Process.Pid }

func (p *terminalProcess) Read(b []byte) (int, error)  { return p.tty.Read(b) }
func (p *terminalProcess) Write(b []byte) (int, error) { return p.tty.Write(b) }

func (p *terminalProcess) resize(rows, cols int) error {
	return pty.Setsize(p.tty, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

// stop terminates the process tree, reaps the leader and closes the pty.
func (p *terminalProcess) stop() {
	p.once.Do(func() {
		terminateTree(p.cmd)
		_ = p.tty.Close()
		_ = p.cmd.Wait()
	})
}
