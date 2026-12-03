package workers

import (
	"context"
	"io"
)

// LaunchRequest describes a process in an already authorized workspace.
// Executable and Args must not contain credentials. EnvAllowlist contains
// only approved non-secret environment variable names, not values.
type LaunchRequest struct {
	Executable   string
	Args         []string
	WorkingDir   string
	EnvAllowlist []string
}

// Launcher starts an owned process without invoking a shell or inheriting
// arbitrary host environment variables. The context governs process lifetime.
type Launcher interface {
	Start(context.Context, LaunchRequest) (Process, error)
}

// Process exposes stdio and cleanup independently of the execution backend.
// The caller closes Stdin and drains Stdout and Stderr before calling Wait
// (also on cancellation). Wait reaps resources and returns the exit status.
// Kill must be safe to repeat and to call concurrently with Wait.
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser
	Kill() error
	Wait() error
}

// LocalLauncher runs on the host. A working directory is not filesystem
// isolation: use a sandbox launcher when isolation is required.
type LocalLauncher struct{}

var _ Launcher = LocalLauncher{}
