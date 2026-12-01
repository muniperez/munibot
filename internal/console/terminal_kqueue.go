//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package console

import (
	"errors"
	"syscall"
)

// waitExit blocks until the process has exited, without reaping it (wait4
// would reap it). It returns early if the process is already gone.
func waitExit(pid int, _ <-chan struct{}) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return
	}
	defer syscall.Close(kq)
	ev := syscall.Kevent_t{Ident: uint64(pid), Filter: syscall.EVFILT_PROC, Flags: syscall.EV_ADD | syscall.EV_ONESHOT, Fflags: syscall.NOTE_EXIT}
	out := make([]syscall.Kevent_t, 1)
	for {
		n, err := syscall.Kevent(kq, []syscall.Kevent_t{ev}, out, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = n
		return
	}
}
