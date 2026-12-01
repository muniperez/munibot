//go:build !unix

package console

import (
	"errors"
	"os"
)

type terminalProcess struct{ tty *os.File }

func startTerminalProcess(LoginCommand, []string) (*terminalProcess, error) {
	return nil, errors.New("provider login terminal requires a unix host")
}

func (*terminalProcess) pid() int              { return 0 }
func (*terminalProcess) resize(int, int) error { return nil }
func (*terminalProcess) stop()                 {}
