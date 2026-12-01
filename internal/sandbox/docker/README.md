# Docker sandbox

`Manager` implements `ports.SandboxManager`; `Manager.Launcher(id)` returns a
`workers.Launcher` that runs worker CLIs inside that sandbox through Docker
exec with stdio attached (no shell, no TTY). Build the engine with
`NewEngine()` (standard `DOCKER_HOST`/`DOCKER_*` environment).

## What each sandbox gets

- One container per attempt or validation run, running the configured image.
  The image must be pinned by digest (`name@sha256:<64 hex>`, e.g. the
  `deploy/worker-image` build); tags are rejected. Images are never pulled
  implicitly. The configured keepalive replaces the image entrypoint.
- Numeric non-root user (`1000:1000` by default; uid/gid 0 are rejected),
  not privileged, `--cap-drop ALL`, `no-new-privileges`, read-only root
  filesystem, private IPC, Docker init as PID 1, and tmpfs for `/tmp` and
  the home directory (tmpfs usage counts toward the memory limit).
- CPU, memory (no swap), and PID limits. Zero limits take
  `Options.DefaultLimits` (2 CPUs, 4096 MiB, 1024 PIDs); limits are never
  unbounded. Effective limits must be within 0.01–512 CPUs, 16 MiB–4 TiB
  memory, and 16–4194304 PIDs.
- The task worktree bind-mounted read-write at `/workspace` (read-only when
  `SandboxSpec.ReadOnly`). It is the only writable host path. Bind mounts keep
  host ownership, so the worktree must be writable by the sandbox uid/gid.
- For a linked worktree (`.git` file, as created by `internal/sandbox/worktree`),
  the repository's common Git dir (`<root>/mirrors/<repo>.git`) is mounted
  **read-only** at the same absolute path the `.git` file names, so read-only
  Git commands (`status`, `diff`, `log`) work. Commits, fetches, and other
  writes to Git metadata fail; the control plane collects changes from the
  worktree on the host. The layout is verified first: the gitdir must be
  `<common>/worktrees/<name>` inside `Options.WorktreeRoot`, and its
  `gitdir` back-pointer must name this worktree's `.git`. A symlinked `.git`
  or any other layout is refused. `safe.directory=*` is set through the
  environment because host ownership differs from the sandbox uid.
- Network `none` by default. `allowlist` fails closed unless both
  `Options.Egress.Network` and `Options.Egress.ProxyURL` are configured.
  The network must be operator-created with `docker network create
  --internal` (verified on every allowlist create; `host`, `bridge`,
  `container:*` and similar modes are rejected), and its only reachable
  egress must be the allowlisting proxy. Docker cannot filter by host name,
  so the proxy enforces `AllowedHosts` (exposed as the
  `io.munibot.allowed-hosts` label; `HTTP(S)_PROXY` points at the proxy).
- `io.munibot.*` labels (instance, workspace, job, subtask, run) used by
  `ListSandboxes` for orphan reconciliation. Lifecycle calls refuse
  containers that lack this instance's labels.

## Mount sources

`Options.WorktreeRoot` (the worktree manager's root) is required. Every mount
source is resolved through symlinks once, must resolve strictly inside its
authorized root (the worktree root, or the provider's credential root), and
the resolved path is what gets bound, so a symlink cannot redirect a mount
elsewhere. Directories containing the Docker socket are rejected, so the
socket is never mounted. A narrow time-of-check window remains if a process
with write access to the root swaps a directory between validation and
container creation; keep the roots writable only by the daemon.

## Credentials are not isolated from the agent

For a provider listed in `Options.Credentials`, the account home
`<Root>/<CredentialRef>` is mounted read-only at `Target`. A provider without
an entry cannot run with credentials (`ErrFailedPrecondition`); there is no
fallback to other accounts or API keys.

Read-only only prevents modification. Any process in the sandbox, including
untrusted repository code the agent runs, can read the mounted credentials
and, with network access, send them elsewhere. The mount is not a security
boundary. Use a dedicated, minimally scoped account per provider, keep egress
at `none` or a tight allowlist, and treat a credential as exposed to any
repository a task runs against. Providers whose CLI needs writable or
host-keychain credential state are unavailable for sandbox execution until
verified (`docs/specs/workers.md`).

## Process control

Docker cannot signal an individual exec process. `Process.Kill`, launcher
context cancellation, and an `Exec` timeout therefore kill the whole sandbox
container, which also stops any descendants. Run one worker process per
sandbox and create a new sandbox after a kill. `StopSandbox` returns only
after the engine reports the container stopped.

The exec attach handshake is bounded by the caller's context. If it fails,
the process may or may not have started, so the sandbox is killed. If the
exit status cannot be confirmed after output ends, `Process.Wait` kills the
sandbox; if that kill also fails, `Wait` returns an error wrapping
`ErrCleanupUncertain`, `Kill` stays retryable, and callers should report
`workers.SessionResult.CleanupUncertain` and reconcile the sandbox.

## Tests

Docker tests use `alpine/git` (by its pulled digest) and skip when no Docker provider is healthy.
They remove every container they create.
