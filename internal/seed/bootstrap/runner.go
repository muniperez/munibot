package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	// HostKeys are the pinned public host keys, each "<type> <base64>".
	// Runners must refuse to connect unless the host proves one of them.
	HostKeys []string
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

// Runner executes commands on a remote host.
//
// Run returns a non-nil error only when the command could not be run or its
// outcome is unknown (connection, authentication, host key, or transport
// failure). A command that ran and exited non-zero returns a nil error and a
// non-zero ExitCode. Run must verify the host against t.HostKeys.
//
// ScanHostKeys fetches the host's public keys without authenticating them.
// The stages call it only on first contact with an endpoint and journal the
// result, so every later connection, including every one that carries a
// secret, is pinned to the keys seen first.
type Runner interface {
	Run(ctx context.Context, t Target, c Command) (Result, error)
	ScanHostKeys(ctx context.Context, t Target) ([]string, error)
}

// ErrTransport marks a failure to reach or talk to the host.
var ErrTransport = errors.New("ssh transport failure")

// OpenSSH runs commands with the local OpenSSH client so the operator's
// agent, keys, and ssh_config apply, and Tailscale SSH works unchanged.
type OpenSSH struct {
	// Binary is the ssh executable. Defaults to "ssh".
	Binary string
	// KeyscanBinary is the ssh-keyscan executable. Defaults to
	// "ssh-keyscan".
	KeyscanBinary string
	// KnownHostsDir is a private directory where Run writes a known_hosts
	// file holding exactly the target's pinned keys. Required.
	KnownHostsDir string
	// IdentityFile optionally selects a private key file.
	IdentityFile string
	// ConnectTimeout defaults to 15 seconds.
	ConnectTimeout time.Duration
}

// Run implements [Runner].
func (o *OpenSSH) Run(ctx context.Context, t Target, c Command) (Result, error) {
	kh, content, err := o.knownHosts(t)
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(kh, []byte(content), 0o600); err != nil {
		return Result{}, fmt.Errorf("write pinned host keys: %w", err)
	}
	args, err := o.args(t, c, kh)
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

// ScanHostKeys implements [Runner] with ssh-keyscan.
func (o *OpenSSH) ScanHostKeys(ctx context.Context, t Target) ([]string, error) {
	if !validSSHWord(t.Host) {
		return nil, fmt.Errorf("invalid ssh host %q", t.Host)
	}
	bin := o.KeyscanBinary
	if bin == "" {
		bin = "ssh-keyscan"
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "-T", "15", "-t", "ed25519,ecdsa,rsa", "-p", strconv.Itoa(portOf(t)), "--", t.Host)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: scan host keys of %s: %w: %s", ErrTransport, t.Host, err, tail(stderr.String()))
	}
	keys := parseKeyscan(string(out))
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: %s returned no host keys", ErrTransport, t.Host)
	}
	return keys, nil
}

// parseKeyscan turns ssh-keyscan output into sorted "<type> <base64>" keys.
func parseKeyscan(out string) []string {
	var keys []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") || !validKeyType(f[1]) {
			continue
		}
		keys = append(keys, f[1]+" "+f[2])
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func validKeyType(t string) bool {
	return strings.HasPrefix(t, "ssh-") || strings.HasPrefix(t, "ecdsa-") || strings.HasPrefix(t, "sk-")
}

func portOf(t Target) int {
	if t.Port == 0 {
		return 22
	}
	return t.Port
}

// hostKeyAlias names the target in the pinned known_hosts file, so keys
// recorded for one endpoint never authenticate another.
func hostKeyAlias(t Target) string {
	return fmt.Sprintf("munibot-seed-%s-%d", strings.NewReplacer(":", "_", "[", "", "]", "").Replace(t.Host), portOf(t))
}

// knownHosts returns the path and content of the pinned known_hosts file.
func (o *OpenSSH) knownHosts(t Target) (string, string, error) {
	if o.KnownHostsDir == "" {
		return "", "", errors.New("openssh runner: KnownHostsDir is required")
	}
	if len(t.HostKeys) == 0 {
		return "", "", fmt.Errorf("refusing to connect to %s: no pinned host keys", t.Host)
	}
	if !validSSHWord(t.Host) {
		return "", "", fmt.Errorf("invalid ssh host %q", t.Host)
	}
	alias := hostKeyAlias(t)
	var b strings.Builder
	for _, k := range t.HostKeys {
		f := strings.Fields(k)
		if len(f) != 2 || !validKeyType(f[0]) {
			return "", "", fmt.Errorf("invalid pinned host key for %s", t.Host)
		}
		fmt.Fprintf(&b, "%s %s %s\n", alias, f[0], f[1])
	}
	return filepath.Join(o.KnownHostsDir, "known_hosts-"+alias), b.String(), nil
}

func (o *OpenSSH) args(t Target, c Command, knownHostsFile string) ([]string, error) {
	if !validSSHWord(t.Host) {
		return nil, fmt.Errorf("invalid ssh host %q", t.Host)
	}
	if !validSSHWord(t.User) {
		return nil, fmt.Errorf("invalid ssh user %q", t.User)
	}
	timeout := o.ConnectTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	args := []string{
		"-T",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UpdateHostKeys=no",
		"-o", "GlobalKnownHostsFile=/dev/null",
		"-o", "UserKnownHostsFile=" + knownHostsFile,
		"-o", "HostKeyAlias=" + hostKeyAlias(t),
		"-o", "ConnectTimeout=" + strconv.Itoa(int(timeout.Seconds())),
		"-p", strconv.Itoa(portOf(t)),
		"-l", t.User,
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
