package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Target is the SSH endpoint of the host being bootstrapped.
type Target struct {
	// Host is an IP address or host name. It must not start with "-".
	Host string
	// Port defaults to 22.
	Port int
	// User is the remote login. Scripts run through `sudo -n` unless it is
	// "root".
	User string
}

// Command is one non-interactive remote step.
//
// Script is not secret: it may appear in the remote process list and in
// local diagnostics. Secret material must be passed only through Stdin,
// which travels over the encrypted SSH channel and is consumed by the script
// (for example with `cat > file`).
type Command struct {
	// Name is a stable identifier for logs and test fakes, such as
	// "docker.check".
	Name   string
	Script string
	Stdin  []byte
}

// Result is the outcome of a command that ran to completion on the host.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Runner executes commands on a remote host. Implementations return a
// non-nil error only when the command could not be run or its outcome is
// unknown (connection, authentication, or transport failure). A command that
// ran and exited non-zero returns a nil error and a non-zero ExitCode.
type Runner interface {
	Run(ctx context.Context, t Target, c Command) (Result, error)
}

// ErrTransport marks a failure to reach or talk to the host.
var ErrTransport = errors.New("ssh transport failure")

// OpenSSH runs commands with the local OpenSSH client so the operator's
// agent, keys, and ssh_config apply, and Tailscale SSH works unchanged.
type OpenSSH struct {
	// Binary is the ssh executable. Defaults to "ssh".
	Binary string
	// KnownHostsFile pins host keys for seed runs. New hosts are accepted on
	// first use and changed keys are rejected. Empty uses the ssh default.
	KnownHostsFile string
	// IdentityFile optionally selects a private key file.
	IdentityFile string
	// ConnectTimeout defaults to 15 seconds.
	ConnectTimeout time.Duration
}

// Run implements [Runner].
func (o *OpenSSH) Run(ctx context.Context, t Target, c Command) (Result, error) {
	args, err := o.args(t, c)
	if err != nil {
		return Result{}, err
	}
	bin := o.Binary
	if bin == "" {
		bin = "ssh"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = bytes.NewReader(c.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return res, nil
	case ctx.Err() != nil:
		return res, fmt.Errorf("%w: %s on %s: %w", ErrTransport, c.Name, t.Host, ctx.Err())
	case errors.As(err, &exitErr) && exitErr.ExitCode() != 255:
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	default:
		// ssh exits 255 on its own errors, so the remote outcome is unknown.
		return res, fmt.Errorf("%w: %s on %s: %w: %s", ErrTransport, c.Name, t.Host, err, tail(res.Stderr))
	}
}

func (o *OpenSSH) args(t Target, c Command) ([]string, error) {
	if !validSSHWord(t.Host) {
		return nil, fmt.Errorf("invalid ssh host %q", t.Host)
	}
	if !validSSHWord(t.User) {
		return nil, fmt.Errorf("invalid ssh user %q", t.User)
	}
	port := t.Port
	if port == 0 {
		port = 22
	}
	timeout := o.ConnectTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=" + strconv.Itoa(int(timeout.Seconds())),
		"-p", strconv.Itoa(port),
		"-l", t.User,
	}
	if o.KnownHostsFile != "" {
		args = append(args, "-o", "UserKnownHostsFile="+o.KnownHostsFile)
	}
	if o.IdentityFile != "" {
		args = append(args, "-i", o.IdentityFile, "-o", "IdentitiesOnly=yes")
	}
	remote := "sh -c " + shellQuote(c.Script)
	if t.User != "root" {
		remote = "sudo -n " + remote
	}
	return append(args, "--", t.Host, remote), nil
}

func validSSHWord(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, " \t\r\n@'\"\\;")
}

// shellQuote quotes s as a single POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// tail returns the last part of command output for diagnostics.
func tail(s string) string {
	const n = 1024
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = "…" + s[len(s)-n:]
	}
	return s
}
