//go:build unix && !linux

package console

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// terminalLaunch runs the login command directly.
func terminalLaunch(c LoginCommand) (string, []string) { return c.Executable, c.Args }

// terminalGroupGrace bounds how long the group may handle SIGTERM before it
// is killed.
const terminalGroupGrace = 2 * time.Second

// terminateTree signals the command's process group with SIGTERM and then
// SIGKILL after the leader exits or the grace period ends, so same-group
// descendants cannot outlive the session even when the leader already
// exited. The leader must not be reaped yet (it is only observed through
// exited), so the group ID cannot be reused in between.
//
// Residual limitation (macOS and other non-Linux hosts): there is no child
// subreaper, so a descendant that calls setsid(2) or setpgid(2) leaves the
// group and survives. Linux hosts use the subreaper supervisor in
// terminal_linux.go instead.
func terminateTree(cmd *exec.Cmd, exited <-chan struct{}) {
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-exited:
	case <-time.After(terminalGroupGrace):
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = cmd.Process.Kill()
	}
}
