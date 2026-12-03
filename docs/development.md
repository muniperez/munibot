# Development conventions (v1)

These conventions apply to every v1 implementation issue. Read `AGENTS.md`, `docs/architecture.md`, and the specs under `docs/specs/` first.

## Module and toolchain

- Module path: `github.com/muniperez/munibot`.
- Go version: the version in `go.mod` (Go 1.27). CI reads it from `go.mod`.
- Required checks: `go build ./...`, `go vet ./...`, and `go test -race ./...`. CI runs them on every PR.

## Package layout and ownership

| Package | Purpose |
|---|---|
| `cmd/munibot` | `main` only; calls `internal/cli`. |
| `internal/cli` | Cobra command tree. Each feature adds its commands in its own file, such as `seed.go` or `serve.go`, and registers them in `root.go` with one line. |
| `internal/domain` | Entities, IDs, the job state machine, and typed errors. Uses only the standard library and `github.com/google/uuid`. No I/O. |
| `internal/ports` | Interfaces between the control plane and adapters: repositories, queue, notifier, intake, worker registry, sandbox, Git, authenticator, and clock. |
| `internal/config` | Loads and validates the config file and environment variables. Config holds secret references, never secret values. |
| `internal/store/postgres` | `pgx/v5` pool, goose migrations embedded from `migrations/`, and repositories that implement the ports. |
| `internal/queue` | River client and job kinds. |
| `internal/auth`, `internal/auth/tailscale` | Principal resolution and authorization policy; the `tsnet` `WhoIs` authenticator. |
| `internal/workers/...` | Worker contract, registry, and selection; plus `acp`, `headless`, `providers/<name>`, `fake`, and `contracttest`. |
| `internal/sandbox/worktree`, `internal/sandbox/docker` | Git worktree management; per-task containers and the process launcher. |
| `internal/orchestrator` | Job lifecycle, planner, dispatcher, validator/publisher, quota, recovery, chat, and permission policy. |
| `internal/gateway/discord` | Discord inbound messages and outbound notifications. |
| `internal/github` | GitHub App client, issue intake poller, and delivery (comments, branches, draft PRs). |
| `internal/console` | Private `tsnet` HTTP console: handlers, templates, and embedded static assets. |
| `internal/seed`, `internal/seed/hetzner`, `internal/seed/bootstrap` | Seed plan/digest/journal engine, Hetzner adapter, and host bootstrap. |
| `internal/app` | Composes the daemon for `munibot serve`. |
| `deploy/` | Worker image Dockerfile, systemd units, and install script. |

## Libraries

Prefer these over custom code: `spf13/cobra`, `knadh/koanf/v2` (YAML plus environment), `jackc/pgx/v5`, `pressly/goose/v3`, `riverqueue/river` with `riverpgxv5`, `bwmarrin/discordgo`, `google/go-github` (latest major), `bradleyfitz/ghinstallation/v2`, `tailscale.com/tsnet`, `coder/acp-go-sdk`, the Docker Engine Go client, `hetznercloud/hcloud-go/v2`, `creack/pty`, `coder/websocket`, `testcontainers-go` with its Postgres module, and the standard library's `log/slog`. The console uses Go `html/template`, htmx, and xterm.js. The htmx and xterm.js files are vendored under `internal/console/static/` and embedded in the binary.

## Testing

- Unit tests use in-memory fakes for ports.
- Tests that need Docker or Postgres use testcontainers-go and call `t.Skip` when Docker is unavailable.
- Tests that need the network, provider CLIs, or cloud accounts are opt-in with `MUNIBOT_SMOKE=1`. They never run by default.

### Live smoke test

`TestLiveLabeledIssueReachesDraftPR` in `internal/app` runs the serve graph (minus the tailnet console) against Postgres, the fake GitHub, and a local git remote from the e2e test, but with a real provider CLI as planner, implementer, and reviewer, in real Docker sandboxes behind the real egress proxy. It is opt-in with `MUNIBOT_LIVE_SMOKE=1`, uses provider quota, and takes several minutes:

```sh
MUNIBOT_LIVE_SMOKE=1 go test ./internal/app -run Live -count=1 -v -timeout 30m
```

Each run builds `munibot-egress-proxy:local` and the worker image (`deploy/worker-image`, tagged `munibot-worker:live-smoke`, about 4 GB, pinned by image ID), so Dockerfile changes are always tested; the layer cache keeps rebuilds fast. On first use it also installs the image's pinned CLIs with `npm ci` into `.local/live-smoke/cli` for the host probes. Logs go to `.local/artifacts/live-smoke/` (`<provider>.log`, `egress-proxy.log`, `build.log`). The test signs in an isolated account home under `.local/live-smoke/run-*`, which it removes afterward. Each run uses its own Docker sandbox instance and egress network prefix, so it never touches another daemon's proxy or sandboxes; it removes its own proxy container afterward. Remove the images yourself when done: `docker image rm munibot-worker:live-smoke munibot-egress-proxy:local`.

| Variable | Default | Purpose |
| --- | --- | --- |
| `MUNIBOT_LIVE_PROVIDERS` | `copilot` | Comma-separated providers to run: `copilot`, `codex`, `gemini`. |
| `MUNIBOT_LIVE_COPILOT_TOKEN` | none (Copilot skips) | Dedicated GitHub token for an account with a Copilot entitlement. It is stored only in the run's isolated home. |
| `MUNIBOT_LIVE_CODEX_AUTH` | `~/.codex/auth.json` | Codex ChatGPT or API-key login copied into the run's isolated `CODEX_HOME`. Sessions write a refreshed login back to that copy, never to the source login. |
| `MUNIBOT_LIVE_GEMINI_AUTH` | none | Gemini Google login: an `oauth_creds.json` file, or a `.gemini` directory holding it and `google_accounts.json`. It is copied into the run's isolated home with settings selecting `oauth-personal`; your own settings are not copied. |
| `MUNIBOT_LIVE_GEMINI_API_KEY` | none | Used when `MUNIBOT_LIVE_GEMINI_AUTH` is unset: a dedicated, metered Gemini API key. Gemini skips when neither is set. |
| `MUNIBOT_LIVE_<PROVIDER>_MODEL` | `auto` (Copilot), `gpt-5.5` (Codex), `flash` (Gemini) | Route model. ChatGPT accounts reject `gpt-5.5`; use a model the account offers (for example its Codex default). |
| `MUNIBOT_LIVE_<PROVIDER>_PATH` | pinned CLI in `.local/live-smoke/cli` | Host CLI for routing probes; it must report the image's pinned version. |
| `MUNIBOT_LIVE_WORKER_IMAGE` | built locally | Digest-pinned worker image to use instead of building. |
| `MUNIBOT_LIVE_ALLOWED_HOSTS` | provider defaults | Extra comma-separated egress hosts. Denials are in `egress-proxy.log`. |

The test fails fast if the account cannot sign in, and when the job is blocked or failed, with its reason code. It passes once a draft PR exists whose head branch on the remote has `hello.txt` containing `hello`, and no work sandbox or sandbox network is left.
- Only add tests for behavior the issue introduces. Don't add tests that only restate constants or types.

## Migrations

- Use goose SQL files in `internal/store/postgres/migrations/` with a 5-digit prefix.
- Number ranges:
  - `00001`–`00099`: identity (users, principals, workspaces, memberships, audit).
  - `00100`–`00199`: work (projects, requests, jobs, plans, subtasks, runs, events, artifacts).
  - `00200`–`00299`: orchestration extras (quota, leases, chat).
  - `00300` and above: later work.
- Never edit a migration after it merges. Every workspace-owned table has non-null `workspace_id` and `owner_id`.

## Errors, logging, and secrets

- Wrap errors with `%w`. Log with `slog`.
- Never log, persist, or put secrets in command arguments.
- Redact provider output before persisting it.
- Use synthetic fixtures only.

## Branches, PRs, and go.mod conflicts

- Branch `issue/<number>-<slug>` from `origin/v1-integration`. Open exactly one PR per issue, with base `v1-integration`, and include `Refs #<number>` in it.
- Add dependencies with `go get`, then run `go mod tidy`.
- Before marking a PR ready, rebase onto the latest `origin/v1-integration`. If `go.mod` or `go.sum` conflict, keep both sides' requirements and run `go mod tidy`.
- Only the issue's owned files may change. If you need a change elsewhere, record it on the issue instead of editing.
