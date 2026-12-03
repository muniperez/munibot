// Package docker implements ports.SandboxManager and a workers.Launcher on
// the Docker Engine API. Each attempt or validation run gets its own
// long-lived, hardened container; worker CLIs and checks run inside it via
// exec with stdio attached.
//
// Every container runs as a non-root numeric user, unprivileged, with all
// capabilities dropped, no-new-privileges, a read-only root filesystem,
// private IPC, tmpfs-backed /tmp and home, CPU/memory/PID limits, no swap,
// and no network unless the allowlist policy is selected, in which case the
// container joins its own internal network whose only other member
// is the manager's allowlisting egress proxy (see Egress).
// Only the task worktree is bind-mounted read-write. The Docker socket is
// never mounted, nor is any host directory containing it.
//
// The selected provider's isolated credential home is mounted read-only
// (an AccountCredential may opt into a writable mount for token refresh).
// Read-only prevents modification, not reading or exfiltration: code running
// in the sandbox, including untrusted repository code, can read and transmit
// any credential it can access. The credential mount is not a security
// boundary. See README.md and docs/architecture.md "Security boundaries".
package docker
