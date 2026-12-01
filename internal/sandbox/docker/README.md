# Docker sandbox

`Manager` implements `ports.SandboxManager`; `Manager.Launcher(id)` returns a
`workers.Launcher` that runs worker CLIs inside that sandbox through Docker
exec with stdio attached (no shell, no TTY). Build the engine with
`NewEngine()` (standard `DOCKER_HOST`/`DOCKER_*` environment).

## What each sandbox gets

- One container per attempt or validation run, running the configured image
  (pin it by digest, e.g. the `deploy/worker-image` build). Images are never
  pulled implicitly.
- Numeric non-root user (`1000:1000` by default; uid/gid 0 are rejected),
  not privileged, `--cap-drop ALL`, `no-new-privileges`, read-only root
  filesystem, private IPC, Docker init as PID 1, and tmpfs for `/tmp` and
  the home directory (tmpfs usage counts toward the memory limit).
- CPU, memory (no swap), and PID limits. Zero limits take
  `Options.DefaultLimits` (2 CPUs, 4096 MiB, 1024 PIDs); limits are never
  unbounded.
- The task worktree bind-mounted read-write at `/workspace` (read-only when
  `SandboxSpec.ReadOnly`). It is the only writable host path. Bind mounts keep
  host ownership, so the worktree must be writable by the sandbox uid/gid.
- Network `none` by default. `allowlist` requires `Options.Egress.Network`: a
  pre-created network whose only way out is an allowlisting proxy. Docker
  cannot filter by host name, so the proxy enforces `AllowedHosts` (exposed
  as the `io.munibot.allowed-hosts` label and, if configured, through
  `HTTP(S)_PROXY`). Without an egress network, allowlist requests fail.
- `io.munibot.*` labels (instance, workspace, job, subtask, run) used by
  `ListSandboxes` for orphan reconciliation. Lifecycle calls refuse
  containers that lack this instance's labels.

The Docker socket is never mounted: mount sources are resolved through
symlinks and rejected if they are the host root or contain the engine socket.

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

## Tests

Docker tests use `alpine:3.20` and skip when no Docker provider is healthy.
They remove every container they create.
