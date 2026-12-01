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
  Each allowlist sandbox gets its own network, `<Egress.Network>-<suffix>`
  (named by the `io.munibot.egress-network` label), created `--internal`
  with IPv6 off and `com.docker.network.bridge.inhibit_ipv4` (no host-side
  bridge address), shared only with the proxy and removed by
  `RemoveSandbox`. So a sandbox has no route out and reaches neither other
  sandboxes nor the host. The sandbox gets DNS server `127.0.0.1` (Docker's
  embedded resolver still answers the proxy alias; every other name fails)
  and IPv6 disabled by sysctl. `HTTP(S)_PROXY` points at `ProxyURL`, which
  must be `http://<name>:<port>`. Egress networks with no sandbox that are
  older than five minutes are pruned on the next allowlist create.
- The manager runs the egress proxy itself (`prepareEgressNetwork`, before
  each allowlist sandbox): one container per instance,
  `munibot-<instance>-egress-proxy`, from `Options.Egress.ProxyImage`
  (default `munibot-egress-proxy:local`, built from `deploy/egress-proxy`;
  never pulled). It is created on `Options.Egress.OutboundNetwork` (default
  `bridge`) and joined to each sandbox network under the `ProxyURL` host
  name as an alias. Before the sandbox starts, the manager verifies the
  network and the proxy's attachments, then runs a short-lived probe
  container on the sandbox network that must resolve the alias and connect.
  A probe left by a crash or failed removal (labeled `io.munibot.egress-probe`)
  is removed by `ReclaimLeftovers`, which recovery calls on every pass, and
  before orphaned egress networks are pruned.
  The proxy runs as `65534:65534` with a read-only root, all capabilities
  dropped, and memory/PID/CPU limits. It is labeled `io.munibot.egress-proxy`
  (not `io.munibot.managed`), so reconciliation never lists or removes it,
  and `io.munibot.egress-config` records a hash of its image ID and
  configuration: a missing, stopped, or outdated proxy is replaced. On
  every allowlist create, the proxy (new or reused) is reattached to any
  existing sandbox network it is missing from; attachment is retried, and
  the new sandbox fails closed if its own attachment can't be verified. A container
  with that name that lacks this instance's label is never touched
  (`ErrFailedPrecondition`). `CheckEgress` reports a missing image or
  outbound network at startup.
- The proxy (`internal/sandbox/egress`) permits CONNECT and plain HTTP
  (via `elazarl/goproxy`) only to `Options.Egress.AllowedHosts` (`host`,
  `*.domain`, optionally `:port`; no port means 443 only) and refuses IP
  literals unless listed. A CONNECT tunnel must begin with a TLS
  ClientHello whose SNI equals the CONNECT host (none for a listed IP).
  Each dial resolves once and connects to the vetted address, refusing
  loopback, link-local (incl. metadata), multicast, unspecified, the
  outbound network's gateways and the host's interface addresses
  (`--deny`, from `net.InterfaceAddrs` when the proxy is (re)created;
  `NewManager` therefore refuses a remote Engine when egress is set), and private, CGNAT/tailnet, or
  other non-public addresses. Each denial is logged with the client
  address, destination host:port, and SNI only. A sandbox's `AllowedHosts`
  (recorded as the `io.munibot.allowed-hosts` label) must be a subset of
  the proxy allowlist, or creation fails with `ErrFailedPrecondition`. An
  empty allowlist denies all egress.
- `io.munibot.*` labels (instance, workspace, job, subtask, run) used by
  `ListSandboxes` for orphan reconciliation. Lifecycle calls refuse
  containers that lack this instance's labels. A chat turn's sandbox has no
  job: it carries `io.munibot.owner-kind=chat` and a run label, mounts no
  repository, and gets a private tmpfs as its working directory.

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
