//go:build unix && !linux

package console

import (
	"errors"
	"os/exec"
	"syscall"
)

// terminalLaunch runs the login command directly.
func terminalLaunch(c LoginCommand) (string, []string) { return c.Executable, c.Args }

// terminateTree kills the command's process group before the leader is
// reaped, so the group ID cannot be reused in between.
//
// Residual limitation (macOS and other non-Linux hosts): there is no child
// subreaper, so a descendant that calls setsid(2) or setpgid(2) leaves the
// group and survives. Linux hosts use the subreaper supervisor in
// terminal_linux.go instead.
func terminateTree(cmd *exec.Cmd) {
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = cmd.Process.Kill()
	}
}
