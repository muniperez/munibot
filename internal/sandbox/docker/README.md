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
  `SandboxSpec.ReadOnly`). It and the sandbox's own Git dir (below) are the
  only writable host paths. Bind mounts keep
  host ownership, so the worktree must be writable by the sandbox uid/gid.
- For a linked worktree (`.git` file, as created by `internal/sandbox/worktree`),
  the repository's common Git dir (`<root>/mirrors/<repo>.git`) is mounted
  **read-only** at the same absolute path the `.git` file names, so read-only
  Git commands (`status`, `diff`, `log`) work and the mirror is never written
  from a sandbox. A writable sandbox also gets its own Git dir, mounted
  read-write at `/munibot/git` (`GIT_DIR`, with `GIT_WORK_TREE=/workspace`):
  HEAD is the task branch, objects borrow the mirror's through alternates, and
  the index is copied from the worktree. Commits inside the sandbox write only
  this directory (`<WorktreeRoot>/sandboxes/<name>/git`, labeled
  `io.munibot.git`). `StopSandbox` imports the task branch once the container
  has stopped: it copies only regular loose-object and pack files into a
  daemon-created repository, fetches from it into the mirror with
  `fetch.fsckObjects`, and fast-forwards the task branch from the commit it had
  at creation (compare-and-swap). Other refs, rewritten history, symlinked refs,
  and the sandbox's Git config are never used. Import is idempotent;
  `RemoveSandbox` deletes the directory. The layout is verified first: the gitdir must be
  `<common>/worktrees/<name>` inside `Options.WorktreeRoot`, and its
  `gitdir` back-pointer must name this worktree's `.git`. A symlinked `.git`
  or any other layout is refused. `safe.directory=*` is set through the
  environment because host ownership differs from the sandbox uid.
- Network `none` by default. `allowlist` fails closed unless both
  `Options.Egress.Network` and `Options.Egress.ProxyURL` are configured.
  The network must be operator-created with `docker network create
  --internal` (verified on every allowlist create; `host`, `bridge`,
  `container:*` and similar modes are rejected), so a sandbox has no route
  out and cannot connect to any address directly. `HTTP(S)_PROXY` points at
  `ProxyURL`, which must be `http://<name>:<port>`.
- The manager runs the egress proxy itself (`ensureEgressProxy`, before each
  allowlist sandbox): one container per instance,
  `munibot-<instance>-egress-proxy`, from `Options.Egress.ProxyImage`
  (default `munibot-egress-proxy:local`, built from `deploy/egress-proxy`;
  never pulled). It is created on `Options.Egress.OutboundNetwork` (default
  `bridge`) and then joined to the internal network under the `ProxyURL` host
  name as an alias. It runs as `65534:65534` with a read-only root, all
  capabilities dropped, and memory/PID/CPU limits. It is labeled
  `io.munibot.egress-proxy` (not `io.munibot.managed`), so reconciliation
  never lists or removes it, and `io.munibot.egress-config` records a hash of
  its image ID and configuration: a missing, stopped, or outdated proxy is
  replaced. A container with that name that lacks this instance's label is
  never touched (`ErrFailedPrecondition`).
- The proxy (`internal/sandbox/egress`, built on `elazarl/goproxy`) permits
  CONNECT and plain HTTP only to `Options.Egress.AllowedHosts` (`host`,
  `*.domain`, optionally `:port`; no port means 443 only), refuses IP
  literals unless listed, and refuses names that resolve to private,
  loopback, link-local, CGNAT/tailnet, or other non-public addresses. Each
  denial is logged with the client address and destination host:port only.
  A sandbox's `AllowedHosts` (recorded as the `io.munibot.allowed-hosts`
  label) must be a subset of the proxy allowlist, or creation fails with
  `ErrFailedPrecondition`. An empty allowlist denies all egress.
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

`Options.AccountCredentials` instead names each account's own home. Account
homes and credential roots must not overlap (be equal, nested, or contain one
another), checked lexically at construction and again after resolving
symlinks before each bind, so an alias cannot expose another account's
credentials.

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
