# Operations guide

This guide is for the single operator of a MuniBot instance. For first-time setup see the [quickstart in the README](../README.md#quickstart). Design background: [architecture](architecture.md) and the [seed spec](specs/seed.md).

## Configuration reference

`munibot serve` reads one YAML file, chosen by `--config FILE` or, when the flag is absent, the `MUNIBOT_CONFIG` environment variable. The seeded systemd unit (`deploy/systemd/munibot.service`) sets `MUNIBOT_CONFIG=/etc/munibot/config.yaml` and reads extra environment from `/etc/munibot/munibot.env`. A complete synthetic file is in [`example/munibot.yaml`](../example/munibot.yaml).

Rules that apply everywhere:

- **Secrets are references**, never values. Each secret field takes exactly one of `file: /path` (read and trimmed) or `env: NAME`. Keep secret files outside the config, mode `0600`, owned by the `munibot` user.
- **Environment overrides.** `MUNIBOT_*` variables override scalar settings and map entries; `__` separates nesting (`MUNIBOT_GITHUB__APP_ID=123456`). `projects` and the other lists are YAML-only. `MUNIBOT_CONFIG` and `MUNIBOT_SMOKE` are switches, not keys.
- **Strict loading.** Unknown keys, unknown `MUNIBOT_*` names, and invalid values fail startup with field paths only; error messages never echo values.

| Section | Key | Notes |
| --- | --- | --- |
| `database` | `url` (secret ref) | Required. Postgres DSN. Migrations run at startup. |
| `tailscale` | `hostname`, `state_dir`, `auth_key` (optional ref) | Hostname defaults to `munibot` (lowercase DNS label). `state_dir` must be absolute and persists the node identity. |
| `discord` | `enabled`, `bot_token` (ref, required when enabled), `allowed_channel_ids` | Slash commands: `/work`, `/status`, `/approve`, `/reject`, `/cancel`, `/link`. |
| `github` | `app_id`, `installation_id`, `private_key` (ref) | Optional section; once any of the three is set, all are required. |
| `github` | `bot_id`, `bot_login` | Optional bot identity for delivery. Set both or neither. Without them, delivery resolves `<slug>[bot]` lazily. |
| `github` | `oauth_client_id` | Public OAuth client ID for GitHub device-flow linking. No client secret is configured. Empty disables GitHub linking. |
| `workers` | `enabled`, `versions` | Providers: `claude`, `codex`, `copilot`, `gemini`, `grok`, `muse`, `opencode`. Every enabled provider needs a pinned version. |
| `workers.capacity` | `work` / `chat` pools: `global`, `workspace`, `provider`, `account` | Defaults: work 4/2/4/2, chat 1/1/1/1. Chat slots are never loaned to work. |
| `sandbox` | `root`, `session_timeout`, `image` | `root` absolute; timeout default `1h`. `image` is the digest-pinned worker image (`name@sha256:...`, built from `deploy/worker-image`); required once any route is configured. |
| `sandbox.egress` | `network`, `proxy_url`, `allowed_hosts`, `deny_cidrs` | Restricted provider egress for planner, implementer, and reviewer sandboxes; required once any route is configured. See [Sandbox egress](#sandbox-egress). |
| `policy` | `default` | `none` (default), `plan`, or `plan_and_publish`. |
| `policy` | `permission_mediation` | Workspace-wide. `sandbox` (default) permits headless CLIs in Docker; `required` only selects transports with verified permission visibility and pause. Independent of plan and publish approvals. Under `sandbox`, headless chat turns run in per-turn Docker sandboxes (see [Chat sandboxes](#chat-sandboxes)); under `required`, chat cannot start on a headless route. Set this key in YAML or via `MUNIBOT_POLICY__PERMISSION_MEDIATION`. |
| `projects[]` | `name`, `repo`, `base_branch`, `allowed_branches`, `policy` | `repo` is `owner/name`. `base_branch` defaults to `main`; `allowed_branches` defaults to the base branch; `policy` overrides `policy.default` for that project. |

### Provider accounts, attestations, routes

```yaml
projects:
  - {name: example-app, repo: example-org/example-app}

workers:
  enabled: [claude, codex]
  versions: {claude: "1.0.0", codex: "1.0.0"}   # pinned CLI versions
  accounts:            # isolated credentials per provider login
    - id: claude-main
      provider: claude
      executable: /usr/local/bin/claude   # absolute, pinned CLI
      version: "1.0.0"                    # must equal the attested version
      home_dir: /var/lib/munibot/providers/claude/main   # unique per account
      credential_mount: /run/munibot/credentials/claude  # optional; omit = no credentials in sandbox
      concurrency: 2                      # defaults to workers.capacity.work.account
    - {id: codex-main, provider: codex, executable: /usr/local/bin/codex, version: "1.0.0",
       home_dir: /var/lib/munibot/providers/codex/main}
  attestations:        # only attested combinations are selectable
    - {provider: claude, version: "1.0.0", account: claude-main, transport: claude-stream-json,
       verified_at: 2026-01-01, claims: [auth, streaming, cancel]}
    - {provider: codex, version: "1.0.0", account: codex-main, transport: codex-exec,
       verified_at: 2026-01-01, claims: [auth, streaming, cancel]}
  routes:
    reviewer_distinct_provider: true
    default:
      planner:     [{provider: claude, transport: claude-stream-json, model: model-a, account: claude-main}]
      implementer: [{provider: claude, transport: claude-stream-json, model: model-a, account: claude-main}]
      reviewer:    [{provider: codex,  transport: codex-exec, model: model-b, account: codex-main}]
      chat:        [{provider: claude, transport: claude-stream-json, model: model-a, account: claude-main}]
    projects:
      example-app:           # must be a configured project name
        reviewer: [{provider: codex, transport: codex-exec, model: model-c, account: codex-main}]
```

This fragment is valid together with the required `database`, `tailscale.state_dir`, `sandbox.root`, `sandbox.image`, and `sandbox.egress` settings; see [`example/munibot.yaml`](../example/munibot.yaml) for a full file.

- **Accounts.** `id` is a unique lowercase identifier; `home_dir` values must be isolated: no account's home may equal, contain, or sit inside another's, also after resolving symlinks; `credential_mount` is an absolute, clean, non-root path. The provider must appear in `workers.enabled`.
- **How accounts run.** `munibot serve` probes each account's host CLI (`executable`, or the provider binary on `PATH`) with `HOME=home_dir`; an account whose CLI is missing is skipped with a warning. Task sessions run the pinned CLI from the worker image (`/opt/worker-clis/node_modules/.bin`). With `credential_mount`, the account's `home_dir` is mounted read-only at that path and used as the session home (Codex, Copilot and Gemini, which need a writable home, instead seed the tmpfs `/home/worker` with their stored login at each launch; Copilot copies it from the mount, and Gemini and Codex receive it from the daemon on stdin, so sign them in with a plaintext login; see [Copilot](providers/copilot.md#authentication) and [Gemini](providers/gemini.md#sign-in-check)); without it, the session home is an empty `/home/worker`. The console login terminal runs the provider login with `HOME=home_dir`, so keep all `home_dir` values under one parent directory (for example `/var/lib/munibot/providers`). Each account advertises the models its routes name (Claude, Codex, Copilot, Gemini, Grok and Muse), so routing can match them; an account no route uses is skipped. Codex runs with `CODEX_HOME` set to the account home (`home_dir` on the host, `credential_mount` in sandboxes), never inherited from the daemon. In sandboxes, Codex runs with `CODEX_HOME=/home/worker/.codex` on the tmpfs home. The daemon seeds it on each launch: it reads `home_dir/auth.json` without following symlinks (a regular file, at most 32 KiB) and sends it on the process's stdin, so it never appears in arguments. After each session, the same process returns the session's `auth.json` on stdout, before teardown. MuniBot writes it to `home_dir/auth.json` only if it is a JSON object with an API key or ChatGPT access and refresh tokens, the session changed it, and `home_dir/auth.json` still equals the session's seed. A login you replaced during the session is never overwritten. The write is atomic (temporary file and rename in `home_dir`, mode `0600`) and never writes through a symlink. A rotated refresh token invalidates the old one, so MuniBot serializes each Codex account's sessions with one in-process lock per account (planner, implementer, reviewer and chat share it). A session waits for the account's running session to finish, so use more Codex accounts, not a higher `concurrency`, for parallel Codex work. When a sandbox's exit cannot be confirmed (the exit status is unknown and the kill failed), the lock stays held while MuniBot retries the kill, backing off to once a minute. It is released when a kill succeeds, which includes after recovery has stopped or removed the sandbox. **Residual risk:** the lock is not durable. After a daemon crash or restart, a sandbox that survives until recovery removes it could refresh at the same time as a new session, which at worst makes one session fail authentication (sign in again if the stored login was invalidated). Never point two accounts, or a second daemon, at the same Codex `home_dir`. An API key stored in `home_dir` with `codex login --with-api-key` also works; `CODEX_API_KEY` and `OPENAI_API_KEY` are never passed from the daemon environment. Inside the Docker sandbox (and only with the Docker sandbox launcher), Codex runs with `--sandbox danger-full-access`, because its bubblewrap sandbox cannot create namespaces in an unprivileged container and the container (read-only root filesystem, dropped capabilities, egress proxy) is the boundary. Host runs keep `workspace-write`. The host routing probe (`codex --version`, `codex login status`) runs with the daemon's `PATH`, so an npm-installed `codex` shim can find `node`. If the service's `PATH` lacks `node`, set `executable` to the native binary under `node_modules/@openai/codex-*/vendor/*/bin/codex`. Sandboxes run as the daemon's own uid:gid, so the daemon user can keep account homes at `0700`.
- **Copilot and Gemini sign-in checks.** `serve` checks each isolated Copilot account with a short, fixed, non-interactive prompt; this may use provider quota when selecting or starting a session. Gemini is checked without a prompt: `serve` reads `home_dir/.gemini/settings.json` and, for Login with Google, `oauth_creds.json` (an account with no selected auth type or no refresh token is signed out and its CLI is not started), validates a `gemini-api-key` key with a model-list request to `generativelanguage.googleapis.com` from the daemon, then runs ACP `session/new` on the session's own connection (host probes run in a disposable copy of the login). Results are cached per credential fingerprint, so a changed login or key is checked again. A Gemini sandbox without `credential_mount` is signed out, and every Gemini launch sets Google credential and endpoint variables it does not forward to empty, so a checkout's `.env` cannot supply them. The probes do not pass repository inputs and require a positive result. `GEMINI_API_KEY` is forwarded to a Gemini launch only when the settings that launch reads select `gemini-api-key` (metered); other Google key variables are never forwarded. Sandboxes using an API key need `generativelanguage.googleapis.com` in the egress allowlist. Configure the provider's login in the dedicated account home and keep its settings and extensions operator-controlled.
- **Adapter transports.** An account is wired only when it has an attestation for the transport its adapter registers: `claude-stream-json` (claude), `codex-exec` (codex), `grok-headless` (grok), `muse-exec` (muse), and `acp` (copilot, gemini). Routes use the same transport names. `munibot serve` refuses to start with an enabled `opencode` account: the OpenCode adapter needs the daemon's own `HOME` and XDG directories to be the account's, which per-account sandbox homes cannot satisfy.
- **Attestations** record that a provider + version + account + transport combination was verified on `verified_at` (RFC 3339 or `YYYY-MM-DD`) for the listed `claims`. Provider, version, and account must match an account entry. `transport` is `acp` or a provider headless-mode name. Duplicates are rejected. Upgrading a pinned CLI means verifying it again and updating the account `version` and its attestation together.
- **Routes** choose ordered candidates per role (`planner`, `implementer`, `reviewer`, `chat`). If any route is configured, `default` must define planner, implementer, and reviewer. Every candidate must name an existing account of the same provider and an attested combination. Later candidates are explicit, recorded fallbacks, never silent ones.
- **`routes.projects.<name>`** overrides the default candidates for only the roles it defines; other roles fall back to `default`. The key must match a `projects[].name`.
- **`routes.reviewer_distinct_provider`** (default `true`) prefers a reviewer whose provider differs from the implementer's.
- **`routes.opencode_models`** is the only way OpenCode is used (not yet by `munibot serve`, see above). OpenCode is never a route candidate or a fallback for a native CLI. Each mapping needs an attested `opencode` account, and `requested_model` must not already be covered by a native route.

### Sandbox egress

Planner, implementer, and reviewer sandboxes must reach their provider's API; check sandboxes get no network. Docker cannot filter by host name, so MuniBot gives each of these sandboxes its own **internal** Docker network, which has no route out, and sets `HTTP(S)_PROXY` to `proxy_url`. The only other thing on that network is MuniBot's egress proxy, which permits only `allowed_hosts`.

Each sandbox network is named `<network>-<sandbox id>`, created when the sandbox is and removed with it. It has IPv6 disabled and no address on the host side of the bridge (`com.docker.network.bridge.inhibit_ipv4`), so a sandbox can't reach other sandboxes, the Docker host, or anything else on the host's networks. Inside the sandbox, IPv6 is turned off, and Docker's embedded DNS answers only for the proxy name: other lookups fail, so DNS can't carry data out. Networks left behind by a crash are pruned after five minutes. Each concurrent allowlist sandbox uses one address pool from Docker's `default-address-pools`. The stock pools allow about 30 networks; widen them in `/etc/docker/daemon.json` if you run more sandboxes at once.

MuniBot runs the proxy itself. Before each such sandbox starts, it makes sure the container `munibot-<instance>-egress-proxy` is running with the current allowlist, replacing it if it's missing, stopped, or out of date (including when the host's addresses change). It also reattaches the proxy to any running sandbox's network it's missing from, so a failed reattachment is retried on the next sandbox start. At startup, a proxy that is still running with an outdated allowlist is replaced the same way and reattached to the surviving sandbox networks. It then attaches the proxy to the new sandbox's network under the `proxy_url` host name, and starts the sandbox only after a short-lived probe on that network has resolved the name and connected to the proxy. The proxy is on Docker's default `bridge` network for its own outbound access. It runs unprivileged with a read-only root filesystem.

The proxy image is never pulled, and its name is fixed at `munibot-egress-proxy:local`; it isn't configurable. A seeded host gets it from the seed `bootstrap.egress_proxy` stage, which imports the static `egress-proxy` binary from the verified release archive. On a non-seeded or development host, and when upgrading MuniBot, build it yourself. With worker routes configured, `munibot serve` refuses to start until the image is present:

```sh
# Non-seeded or dev hosts and upgrades, from a MuniBot source checkout at the installed version:
docker build -f deploy/egress-proxy/Dockerfile -t munibot-egress-proxy:local .
```

```yaml
sandbox:
  egress:
    network: munibot-egress   # name prefix for the per-sandbox networks
    proxy_url: http://munibot-egress-proxy:3128
    allowed_hosts: [api.anthropic.com, api.openai.com, chatgpt.com]
    # deny_cidrs: [203.0.113.0/24, "2001:db8::/32"]   # publicly numbered internal ranges
```

- **`network`** is a name prefix, not an existing network. MuniBot creates and removes the networks itself.
- **`proxy_url`** must be `http://<name>:<port>`. `<name>` becomes the proxy's alias on each sandbox network, so it must not be an IP address. The proxy serves plain HTTP; HTTPS traffic is tunneled through `CONNECT` and stays end-to-end encrypted.
- **`allowed_hosts`** (at most 64) is enforced. An entry is a host (`api.openai.com`), a wildcard (`*.githubusercontent.com`, which matches subdomains but not the bare domain), and optionally a `:port`. Without a port, only 443 is allowed, so plain `http://` needs an explicit `:80` entry. Everything else is denied with `403`, including IP addresses that aren't listed. An empty list denies all egress.
- **Tunnels must be TLS for the named host.** After `CONNECT`, the first bytes must be a TLS ClientHello whose server name (SNI) equals the `CONNECT` host. A listed IP address must be tunneled without a server name. Other tunnels are closed and logged. The proxy checks only the `CONNECT` host and this visible SNI; it does not terminate TLS, so it never sees what is requested inside the tunnel (see the residual risks below).
- **Destination addresses.** The proxy resolves each allowed name once and connects to the address it checked, so DNS rebinding can't redirect it. It refuses loopback, link-local (including the `169.254.169.254` cloud metadata service and `fe80::/10`), multicast, unspecified, and broadcast addresses, the Docker host's own addresses (its gateway addresses on the proxy's outbound network and every interface address of the host MuniBot runs on, read when the proxy is started or replaced), and private (RFC 1918, IPv6 ULA), CGNAT/tailnet (`100.64.0.0/10`), and other non-public ranges. This applies even to IP addresses listed in `allowed_hosts`.
- **Residual risk: domain fronting.** MuniBot does not terminate TLS, so it checks only the server name, not the HTTP `Host` header inside the encrypted tunnel. A client that sends an allowlisted SNI but a different `Host` header can reach other virtual hosts served by the same allowlisted endpoint, such as other sites behind a shared CDN. Allowlist only hosts whose endpoints you trust not to route this way.
- **Globally numbered internal networks.** Addresses on internal networks that use public (globally routable) numbering aren't denied by default unless they're host interface addresses or Docker gateways. List those ranges in **`deny_cidrs`** (IPv4 or IPv6 CIDRs, at most 256, such as `203.0.113.0/24` or `2001:db8::/32`); the proxy refuses them in addition to its built-in denylist, even for allowlisted names. Invalid CIDRs, including IPv4-mapped IPv6 prefixes (write the IPv4 CIDR instead), fail config validation.
- **Bypass.** Sandboxes have no route out of their network, so connecting directly to an address, or resolving a host without the proxy, fails.
- **Logs.** The proxy logs each denial as JSON with the client address, destination `host:port`, and any TLS server name, never paths, queries, or headers. Read them with `docker logs munibot-<instance>-egress-proxy`. If an agent fails to reach a host it needs, add the host to `allowed_hosts` and restart MuniBot.
- **Docker version.** Requires Docker Engine 25 or newer; tested with Docker Engine 29. MuniBot must run on the Docker host: with egress configured, it refuses to start against a remote Engine (a `DOCKER_HOST` other than a unix socket or local named pipe), because it denies the host's addresses by reading its own interfaces.
- **Migrating from an earlier setup.** Remove any proxy container you ran yourself. The internal network you created for egress is no longer used and can be removed with `docker network rm`.

### Chat sandboxes

With `policy.permission_mediation: sandbox` (the default), a chat turn on a headless route (Claude, Codex, Grok, Muse) runs in its own Docker sandbox. MuniBot creates the sandbox when the turn starts, then stops and removes it when the turn ends. A chat sandbox uses the same image, limits, and egress as work sandboxes, so it reaches only `allowed_hosts`. It mounts no repository. Its working directory is a private tmpfs at `/workspace`, and it mounts only the selected account's credential home, read-only. Chat sandboxes are labeled `io.munibot.owner-kind=chat` and `io.munibot.run`, with no job label.

The turn's chat run record is written before the sandbox is created. If MuniBot cannot confirm that a chat sandbox was removed, the run stays open and its chat slot stays held. Recovery then stops and removes the sandbox and releases the slot. Recovery also removes chat sandboxes whose run is finished or missing, with no evidence retention. With `required`, headless chat routes are rejected, and only routes with verified permission mediation can serve chat.

### Sandbox commits

Implementer sandboxes commit to their task branch inside the container. Each writable sandbox gets its own Git directory (`GIT_DIR=/munibot/git`, created under `sandbox.root/worktrees/sandboxes/`) whose objects borrow the read-only repository mirror. When the sandbox stops, MuniBot copies only the new objects, verifies them, and fast-forwards the mirror's task branch; it never accepts other refs or a rewritten branch. The per-sandbox directory is deleted with the sandbox.

Implementer prompts tell the agent to commit its work on the current branch, and sandboxes commit as `MuniBot <munibot@munibot.invalid>` unless the agent passes its own identity. After a successful session, MuniBot commits anything left uncommitted on the task branch inside the sandbox before it stops. ACP adapters do this before tearing down the agent process. This commit ignores system and global Git config and disables hooks, fsmonitor, signing, and the repository's clean/smudge filters. If the worktree is on another branch, has a detached HEAD, has an unfinished merge, rebase, cherry-pick, revert or am, has an uncommitted path with a `filter` attribute (for example Git LFS, which would otherwise be committed unfiltered), or cannot be checked, the attempt fails with `task_finalize_failed` instead of recording an incomplete result. If the job is cancelled while this commit runs, MuniBot waits at most the stop grace before stopping the sandbox.

Residual risk: filter drivers are read once, and an ACP agent is still running while its leftovers are committed, so it could add a driver in between. This commit runs in the same sandbox where the agent already executes code, so the exposure is limited to the content of the commit, which review covers.

The console **Settings** page edits instance settings, provider enablement, policy, projects, and write-only secrets with validation and revision checks. Routes, accounts, and attestations are edited in the YAML file. Restart the service after editing the file (`systemctl restart munibot`); `munibot serve` validates the whole file at startup and refuses to run on errors.

## Health and readiness

Two probes exist, both unauthenticated, serving `GET /healthz` (process is up) and `GET /readyz` (dependencies reachable):

- The **console** serves them on its private tailnet listener, so any tailnet device can check `https://munibot.<tailnet>.ts.net/readyz`.
- `munibot serve --health-addr 127.0.0.1:9090` additionally serves them on a loopback-only listener for host-local monitors. Use a loopback address; the listener has no authentication.

`/readyz` returns `200 ready` only when its checks pass (currently Postgres reachability) and `503 not ready` otherwise. Failure detail is written to the service log, never to the response. `munibot seed status [RUN_ID]` reports the stage and blockers of a seed run from the operator machine.

```sh
curl -fsS http://127.0.0.1:9090/readyz
journalctl -u munibot -f
```

## Logging and redaction

Logs are structured JSON on stdout, collected by journald. Secret values resolved from `file:` or `env:` references are remembered by the daemon and scrubbed, together with common credential shapes (tokens, private keys), from log messages, string attributes, and untrusted worker output before it is persisted or posted to chat. Enable `--debug` only temporarily; redaction is best-effort, so treat logs as sensitive and do not paste them into public issues unreviewed.

## Backup and restore

Back up these items together, to encrypted, operator-controlled storage. Never store them unencrypted off the host.

| Item | Location (seeded default) | Notes |
| --- | --- | --- |
| Postgres database | per `database.url` | Source of truth for jobs, identity, audit, and queue. |
| Config | `/etc/munibot/config.yaml` | Contains references only. |
| Secret files | `/etc/munibot/secrets/`, `/etc/munibot/munibot.env` | Needed to boot; encrypt strictly. |
| Tailscale node state | `tailscale.state_dir` (for example `/var/lib/munibot/tsnet`) | Losing it creates a new node identity and a new hostname. |
| Provider homes | `workers.accounts[].home_dir` | Logged-in CLI state; the console login terminal and worker credential mounts use the account's configured `home_dir`. Optional to back up: you can re-login instead. |
| Seed journal | operator machine (`--journal-dir`, `$MUNIBOT_SEED_DIR`) | Needed to resume or audit a seed run. |

Example (adapt paths and encryption tool):

```sh
sudo -u postgres pg_dump --format=custom munibot > munibot.dump
tar -cf - /etc/munibot /var/lib/munibot/tsnet | age -r <recipient> > munibot-config.tar.age
age -r <recipient> munibot.dump > munibot.dump.age
```

**Restore order:** provision or reuse a host with the same pinned `munibot` version; restore config, secret files, and Tailscale state; stop `munibot`; restore the database (`pg_restore --clean --if-exists`); start `munibot`; verify. **Restore check:** `/readyz` returns `ready`; the console loads over the tailnet and the Jobs page lists prior jobs; `systemctl status munibot` shows no restart loop. Rehearse a restore before relying on a backup. Back up before every upgrade.

## Seed release artifacts

`munibot seed` installs one pinned MuniBot release on the new host. The `release` block of the seed config picks where it comes from. Stage `bootstrap.release` checks it during `seed plan`, again when `seed apply` starts, and again before `seed resume` creates or repairs any provider resource, before any provider call, so a release that can't be installed never leaves you with a billable server.

**Published release (default).** Set `release.version`, `release.installer_sha256` (the SHA-256 of the tag's `deploy/install.sh`), and `release.checksums_sha256` (the SHA-256 of the release's `checksums.txt`). The release must already be published on GitHub. Plan downloads the installer and `checksums.txt`, compares them with the pinned digests, and probes the linux archive for the server's architecture. The architecture comes from `hetzner.server_type`: the `cax` family is `arm64` and every other family is `amd64`. The installer must support offline installs (`MUNIBOT_RELEASE_DIR`); releases whose installer doesn't fail this check. During apply, `bootstrap.munibot` downloads the installer, `checksums.txt`, and the archive once, verifies them, and runs the installer offline from those verified files, so nothing is downloaded twice. The plan shows the result as the `release availability` check:

- `passed`: the release is verified for the server's architecture.
- `failed`: plan names the missing or mismatched asset, its URL, and the HTTP status or digest; a redirect target such as a signed download URL is never shown. Apply and resume print the same details, refuse the plan, and create nothing. Publish the release, pin one that's published, or use local artifacts.

**Local artifacts (pre-release validation).** To validate a build that isn't published, build the linux archive for the server's architecture from the checkout, for example with `goreleaser release --snapshot --clean`. Then point the config at the archive and at the repo installer, and leave out `version`, `installer_sha256`, and `checksums_sha256`:

```yaml
release:
  local_archive: dist/munibot_0.1.0-SNAPSHOT-abc1234_linux_amd64.tar.gz  # GoReleaser name; no other layout is accepted
  local_installer: deploy/install.sh
```

Relative paths resolve against the config file's directory. Plan derives the release tag from the archive name. It records the SHA-256 of the archive, of the installer, and of a one-line `checksums.txt` that seed generates for the archive, and all three are part of the digest. If you rebuild either file after planning, apply is refused as stale; plan again. During apply, `bootstrap.release` uploads the three files over the pinned bootstrap SSH connection to `/var/lib/munibot-seed/artifacts/<tag>/` and verifies them on the host. `bootstrap.munibot` then installs from there, with no download and the same post-install verification. The host architecture must match the archive. If it doesn't, the stage stops for operator action. The installer must support `MUNIBOT_RELEASE_DIR`; use `deploy/install.sh` from the same checkout.

## Upgrades

Upgrades are explicit; nothing upgrades itself, and resuming a seed run never changes an installed version.

1. Read the release notes, note the current (`munibot version`) and target versions.
2. Take a full backup (above).
3. Install the new pinned binary at `/usr/local/bin/munibot` (verify its published checksum).
4. `sudo systemctl restart munibot`. Startup applies database and queue migrations; the Tailscale node identity and data are preserved.
5. Verify `/readyz` and a status check on a test job.
6. Roll back by restoring the previous binary plus the pre-upgrade database backup if a migration has run. Migrations are forward-only, so rolling the binary back without the database backup is unsupported.

Provider CLI upgrades are separate: install the new version, re-verify, update `version` and the attestation in the config, then restart. Do not point an account at an unattested version.

## Alerts

MuniBot does not ship an alert manager. Wire host monitoring to the signals below. Thresholds are starting points; tune them to your load.

| Condition | Signal | Suggested alert |
| --- | --- | --- |
| Service down or not ready | `/healthz` or `/readyz` non-200, `systemctl is-active munibot` | Any failure for 2 minutes. |
| Queue backlog | Growth in runnable rows in the River tables in Postgres (`river_job` with state `available`/`retryable`) | Oldest available job older than 10 minutes. |
| Stuck leases | Jobs and runs whose lease is expired but not reclaimed; recovery logs per minute | Any lease expired for more than 5 minutes. |
| Provider failures | Repeated provider or worker errors, quota waits, and failed account checks in the service log | 3 or more consecutive failures for one account. |
| Disk pressure | `df` on the data volume, the Postgres data directory, `sandbox.root`, and `/var/lib/docker` | Less than 20 percent free (warn) and 10 percent (page). |
| Backups | Age of the latest successful backup | Older than your RPO. |

Stale worktrees under `sandbox.root` and unused Docker images are the usual disk consumers; prune them with the service stopped or idle.

## Network and access

The default deployment exposes no public application port. The console is private HTTPS on the tailnet, and maintenance is Tailscale SSH. If the maintenance path is lost, use the Hetzner console to recover it rather than opening public SSH. Restrict tailnet ACLs to your own devices; they are an outer boundary, and MuniBot still authorizes every request as the enrolled owner.

## Residual credential-mount risk

Provider CLIs authenticate with logged-in home directories. When an account sets `credential_mount`, that directory is mounted into the task sandbox **read-only**. Read-only prevents modification, not reading or exfiltration: a coding agent running untrusted repository code can read and transmit any credential it can access. A credential mount is not a security boundary that makes untrusted code safe.

What to do about it:

- Use dedicated provider accounts with the smallest scope and spend limits; never your primary personal account.
- Keep one account per `home_dir`; do not share homes between providers or accounts.
- Omit `credential_mount` for accounts whose provider does not need credentials inside the sandbox.
- Restrict outbound network from sandboxes where your host allows it, and keep the Docker socket and host secrets out of task containers (MuniBot never mounts them).
- Review job output and audit history; rotate (log out and in again from the console terminal) any account you suspect was exposed, and revoke it at the provider.
- Draft-PR-only delivery and the approval policies reduce what a compromised task can publish, but they do not protect credentials the task can already read.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Startup exits with `config:` errors | The message lists field paths. Fix them; values are never printed. |
| `/readyz` is 503 | Read `journalctl -u munibot` for `not ready`; usually Postgres is unreachable or `database.url` is wrong. |
| Provider is not selectable | Check the account `version` equals the attested version, the `transport` is attested, and the provider is in `workers.enabled`. |
| Labeled issue ignored | The label must be `munibot`, the issue repo must match a configured project's `repo`, the labeler's GitHub identity must be linked to the owner, and the GitHub App must be installed on the repo. |
| Seed plan blocked on `release availability` | The pinned release, its installer, or an archive is not published, or a digest is wrong. The detail names the asset and URL. Publish it, fix the digest, or use local artifacts (see [Seed release artifacts](#seed-release-artifacts)). Nothing was created. |
| Enrollment code expired | Codes are single-use and valid for 1 hour by default. Run `munibot seed resume RUN_ID --digest DIGEST` for the existing run (same digest as the original approval); it continues the run and delivers a new code on your terminal. |
