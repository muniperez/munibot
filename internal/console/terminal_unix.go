//go:build unix

package console

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/creack/pty"
)

// terminalProcess is a login command attached to a pseudo-terminal. The
// started process leads its own session and process group (pty sets
// Setsid). How its whole tree is contained and stopped is platform specific:
// see terminalLaunch and terminateTree.
type terminalProcess struct {
	cmd    *exec.Cmd
	tty    *os.File
	exited chan struct{} // closed once the leader is reaped and the slave closed
	once   sync.Once
}

// startTerminalProcess keeps the pty slave open in this process until the
// leader exits. Closing the slave in the parent right after the fork lets a
// fast-exiting command hang up the terminal before its output is read, so
// the master can report EIO/EOF with output lost. With the slave held open,
// the master reader drains everything the command wrote and only then sees
// EIO, after the monitor goroutine closes the slave.
func startTerminalProcess(c LoginCommand, env []string) (*terminalProcess, error) {
	exe, args := terminalLaunch(c)
	cmd := exec.Command(exe, args...)
	cmd.Dir = c.Home
	cmd.Env = env
	ptmx, slave, err := pty.Open()
	if err != nil {
		return nil, fmt.Errorf("open pty: %w", err)
	}
	if err := pty.Setsize(ptmx, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		_ = ptmx.Close()
		_ = slave.Close()
		return nil, fmt.Errorf("size pty: %w", err)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		_ = slave.Close()
		return nil, fmt.Errorf("start login command in pty: %w", err)
	}
	p := &terminalProcess{cmd: cmd, tty: ptmx, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		_ = slave.Close()
		close(p.exited)
	}()
	return p, nil
}

func (p *terminalProcess) pid() int { return p.cmd.Process.Pid }

func (p *terminalProcess) Read(b []byte) (int, error)  { return p.tty.Read(b) }
func (p *terminalProcess) Write(b []byte) (int, error) { return p.tty.Write(b) }

func (p *terminalProcess) resize(rows, cols int) error {
	return pty.Setsize(p.tty, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

// stop terminates the process tree, closes the pty and waits for the leader
// to be reaped. The tree is only signalled while the leader is unreaped, so
// its process group ID cannot have been reused.
func (p *terminalProcess) stop() {
	p.once.Do(func() {
		select {
		case <-p.exited:
		default:
			terminateTree(p.cmd)
		}
		_ = p.tty.Close()
		<-p.exited
	})
}
