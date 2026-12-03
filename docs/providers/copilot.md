# GitHub Copilot CLI worker adapter

The Copilot adapter runs the native `copilot` CLI through its Agent Client
Protocol server (`copilot --acp --stdio --no-auto-update`) using the generic
[ACP adapter](../../internal/workers/acp/README.md). It lives in
`internal/workers/providers/copilot`; `copilot.New(Config)` returns the worker
and `copilot.ACPConfig(Config)` exposes the underlying `acp.Config` for the
composer (#25). The adapter does not register itself.

## Why ACP

[`docs/specs/workers.md`](../specs/workers.md) prefers ACP when the CLI
supports it. Copilot documents an ACP server and lists CI/CD and multi-agent
orchestration as use cases, so no headless stream parsing is needed. Copilot also
has `-p` with `--output-format json` (JSONL); it is not used.

## Verified facts

Checked 2026-12-01 against Copilot CLI **1.0.117** (macOS, local `copilot --help`)
and the sources below.

| Fact | Evidence |
|---|---|
| `copilot --acp` starts an ACP server; `--stdio` is the default transport and NDJSON is the wire format. It is **public preview** and subject to change. | [ACP server reference](https://docs.github.com/en/copilot/reference/copilot-cli-reference/acp-server), `copilot --help` |
| `copilot version` prints `GitHub Copilot CLI X.Y.Z.` on its first line; the probe parses that line. | Local run on 1.0.117 |
| `--no-auto-update` is a valid flag, so the pinned version cannot change under the worker. | `copilot --help` |
| `--model <model>` selects the model; `auto` lets Copilot choose. Used per request, never with prompt text. | `copilot --help` |
| A client with no `clientInfo` is treated as automation; MuniBot sends `clientInfo`, which Copilot treats as person-driven. Not changed by this adapter. | `copilot help acp` |
| Credentials come from `COPILOT_GITHUB_TOKEN` (then `GH_TOKEN`, `GITHUB_TOKEN`), or the login stored under `COPILOT_HOME` (default `~/.copilot`). | `copilot help environment`, `copilot login --help` |
| Live run: initialize, probe, one prompt (`session_started`, `assistant_message`, `usage`, `session_finished`) and advertised resume succeeded against a signed-in account. | `MUNIBOT_SMOKE=1` smoke test, 2026-12-01 |

## Capability record

| Capability | State |
|---|---|
| Transport | ACP, `Verification{CLIVersions: ["1.0.117"], At: 2026-12-01}`. Any other version is unverified and the registry refuses it. |
| Version probe | `copilot version`, run through the same isolated launcher. |
| Authentication probe | **Operator hook.** See below. |
| Permission mediation | Every ACP `session/request_permission` pauses the session; allow selects only `allow_once`. |
| Resume | Supported only when `SessionIDKey` is set and the agent advertises `session/resume` or `session/load` (advertised by 1.0.117). Session IDs are sealed opaque IDs. |
| Usage events | Emitted by the ACP adapter (observed in the smoke test). Their units are not mapped to a quota signal. |
| Quota, rate limits | **Unknown.** Copilot's ACP error codes are undocumented, so no `ClassifyError` mapping exists. |
| Models | **None assumed.** The catalog depends on the account. Set `Config.Models` from a verified list; an empty model (or `auto`) uses Copilot's default. Model values are checked against a strict pattern so they can't become flags. |
| Tool and sandbox controls | Copilot applies `--available-tools`, `--excluded-tools`, `--sandbox` and similar flags per server, not per session. The adapter sets none, so use MuniBot's own task sandbox. |

## Authentication

Copilot has no read-only status command (`copilot login` is interactive and
`/login` is unavailable over ACP). The adapter therefore requires
`Config.VerifyAccount(ctx, ref)`, which the composer implements against its
credential store (for example confirming that the isolated `COPILOT_HOME` or the
token for `ref` exists and carries a Copilot entitlement). It must not return or
log secrets.

- `nil` hook: authentication stays **unknown** and sessions fail with
  `authentication_required`.
- Hook returns `false` or an error: `authentication_required`.
- Hook returns `true`: authentication is supported for exactly `ref`.

`Config.Home` is required: an absolute, per-account directory. Every launch
(probe and session) runs as `/usr/bin/env HOME=<Home> COPILOT_HOME=<Home>/.copilot
copilot ...`, so neither the host user's home nor its stored login is used. The
inherited environment is reduced to `PATH` plus request-allowlisted names;
`HOME`, `COPILOT_HOME`, `GH_TOKEN` and `GITHUB_TOKEN` are always dropped.
`COPILOT_GITHUB_TOKEN` is forwarded only when `Config.PassToken` is set, which
the composer should do only if that variable is scoped to the account. Token
values are never passed as arguments. Sign in once with
`HOME=<Home> COPILOT_HOME=<Home>/.copilot copilot login`.

Copilot writes logs, caches and session state under its home, so `Home` must be
writable. In a sandbox the account's credential mount is read-only, so the
composer sets `Config.CredentialDir` to the mount and `Home` to the sandbox's
tmpfs home: each launch first copies `.copilot/config.json` and
`.copilot/settings.json` from the mount into `<Home>/.copilot`, then runs the
CLI. A mounted login must therefore be stored in plaintext: the sandbox has no
keychain. Write `{"storeTokenPlaintext": true}` to `<Home>/.copilot/settings.json`
before signing in (`copilot config` does not set this key). The worker image
pre-extracts the CLI's package into `COPILOT_CACHE_HOME=/opt/copilot-cache`,
because the sandbox's tmpfs mounts are `noexec` and Copilot cannot load the
native addons it would otherwise extract into its home.

The sign-in prompt denies every tool kind with `--deny-tool=shell`, `write`,
`read`, `url` and `memory`; 1.0.117 rejects a bare `--deny-tool=*`.

## Unverified

- Whether the ACP `initialize` response reports an authentication state; the
  adapter does not rely on it.
- Copilot error codes for quota, premium-request exhaustion and rate limits.
- Billing and terms for unattended use of an entitlement. [Copilot
  plans](https://docs.github.com/en/copilot/get-started/plans) and premium
  request limits must be reviewed per account; the adapter does not infer them.
- Cancellation bounds and cleanup of Copilot's child processes beyond what the
  ACP adapter's kill-and-reap behavior guarantees.
- Behavior on Linux/Windows, and on versions other than 1.0.117.

## Verification

Offline tests use fakes only (`go test ./internal/workers/providers/copilot`).
The live smoke test makes one short request and uses quota:

```sh
MUNIBOT_SMOKE=1 MUNIBOT_COPILOT_PATH=$(command -v copilot) \
  MUNIBOT_COPILOT_ACCOUNT_HOME=/path/to/isolated/home \
  go test -count=1 -v -run TestSmoke ./internal/workers/providers/copilot
```

The smoke test stubs the account hook as signed in and requires a `success`
outcome and a reply containing `pong`, so run it only against a disposable,
signed-in account home. When bumping the pinned version, rerun
it and update `VerifiedCLIVersions`, `VerifiedRange`, and `VerifiedAt`.

The end-to-end live smoke test drives a labeled issue to a draft PR with the
worker image's pinned Copilot CLI in a real Docker sandbox behind the egress
proxy; see [Live smoke test](../development.md#live-smoke-test):

```sh
MUNIBOT_LIVE_SMOKE=1 MUNIBOT_LIVE_COPILOT_TOKEN=<token> \
  go test ./internal/app -run Live -count=1 -v -timeout 30m
```

Use a dedicated token; without `MUNIBOT_LIVE_COPILOT_TOKEN` the Copilot run
skips. The token's account needs an active Copilot entitlement; without one the sign-in
probe fails with `authentication_required` and the test stops there. The
sandbox egress allowlist it uses is `api.github.com`, `github.com`,
`api.githubcopilot.com`, `*.githubcopilot.com` and `*.githubusercontent.com`.
