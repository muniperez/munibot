//go:build linux

package console

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// On Linux the login command runs under a small supervisor: the daemon
// binary re-executed (via /proc/self/exe) with terminalSupervisorArg. The
// supervisor marks itself a child subreaper (PR_SET_CHILD_SUBREAPER), so
// every descendant that is orphaned, including ones that call setsid(2) to
// leave the process group, is reparented to it rather than to init. When
// the command exits or the supervisor receives SIGTERM/SIGHUP, it SIGKILLs
// its children level by level and reaps until none remain, then exits.
//
// Residual limitation: a descendant that double-forks into another
// subreaper's tree, or is re-parented by ptrace, is outside this boundary;
// cgroup-based containment is a later hardening step.
const terminalSupervisorArg = "__munibot-login-supervisor"

// terminalSupervisorGrace bounds how long stop waits for the supervisor to
// tear down the tree before killing its process group directly.
const terminalSupervisorGrace = 3 * time.Second

func init() {
	if len(os.Args) > 2 && os.Args[1] == terminalSupervisorArg {
		os.Exit(runTerminalSupervisor(os.Args[2], os.Args[3:]))
	}
}

func terminalLaunch(c LoginCommand) (string, []string) {
	return "/proc/self/exe", append([]string{terminalSupervisorArg, c.Executable}, c.Args...)
}

// terminateTree asks the supervisor to kill the tree. If it does not exit in
// time, the process group is killed; the leader is not yet reaped, so the
// group ID cannot have been reused.
func terminateTree(cmd *exec.Cmd, _ <-chan struct{}) {
	_ = cmd.Process.Signal(syscall.SIGTERM)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		var st unix.Siginfo
		// Wait for exit without reaping; cmd.Wait reaps afterwards.
		_ = unix.Waitid(unix.P_PID, cmd.Process.Pid, &st, unix.WEXITED|unix.WNOWAIT, nil)
	}()
	select {
	case <-exited:
	case <-time.After(terminalSupervisorGrace):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func runTerminalSupervisor(exe string, args []string) int {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return 125
	}
	// Terminal job-control signals reach the whole foreground group; the
	// supervisor ignores them for itself only (handled signals reset to the
	// default on exec, so the command still receives them).
	signal.Notify(make(chan os.Signal, 1), syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU)
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, syscall.SIGHUP)

	child, err := os.StartProcess(exe, append([]string{exe}, args...), &os.ProcAttr{
		Env:   os.Environ(),
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		return 127
	}
	var stopping atomic.Bool
	go func() {
		<-term
		stopping.Store(true)
		killChildren()
	}()

	code := 0
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil { // ECHILD: the whole tree is gone.
			return code
		}
		if pid == child.Pid {
			code = ws.ExitStatus()
			if ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
			stopping.Store(true)
		}
		if stopping.Load() {
			killChildren()
		}
	}
}

// killChildren SIGKILLs the supervisor's direct children. Their own
// children are then reparented to the subreaper and killed on the next
// reap.
func killChildren() {
	self := os.Getpid()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if parentPID(pid) == self {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func parentPID(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// waitExit blocks until the process has exited, without reaping it.
func waitExit(pid int, _ <-chan struct{}) {
	var st unix.Siginfo
	for {
		if err := unix.Waitid(unix.P_PID, pid, &st, unix.WEXITED|unix.WNOWAIT, nil); !errors.Is(err, syscall.EINTR) {
			return
		}
	}
}
