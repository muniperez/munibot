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
	cmd        *exec.Cmd
	tty        *os.File
	exited     chan struct{} // closed once the leader has exited (not reaped) and the slave is closed
	done       chan struct{} // closed by stop so waitExit can give up
	once       sync.Once
	signalOnce sync.Once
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
	p := &terminalProcess{cmd: cmd, tty: ptmx, exited: make(chan struct{}), done: make(chan struct{})}
	go func() {
		waitExit(cmd.Process.Pid, p.done)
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

func (p *terminalProcess) leaderExited() <-chan struct{} { return p.exited }

// terminate signals the whole process group; the leader is not reaped.
func (p *terminalProcess) terminate() { p.signalOnce.Do(func() { terminateTree(p.cmd, p.exited) }) }

// stop terminates the process group, reaps the leader and closes the pty.
// The leader is only observed (never reaped) until the group has been
// signalled, so its process group ID cannot have been reused by then.
func (p *terminalProcess) stop() {
	p.once.Do(func() {
		p.terminate()
		// Closing the master first: on macOS unread output blocks the reap.
		_ = p.tty.Close()
		_ = p.cmd.Wait()
		close(p.done)
		<-p.exited
	})
}
