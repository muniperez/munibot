//go:build !unix

package console

import (
	"errors"
)

type terminalProcess struct{}

func startTerminalProcess(LoginCommand, []string) (*terminalProcess, error) {
	return nil, errors.New("provider login terminal requires a unix host")
}

func (*terminalProcess) Read([]byte) (int, error)  { return 0, errors.ErrUnsupported }
func (*terminalProcess) Write([]byte) (int, error) { return 0, errors.ErrUnsupported }
func (*terminalProcess) pid() int                  { return 0 }
func (*terminalProcess) resize(int, int) error     { return nil }
func (*terminalProcess) stop()                     {}
