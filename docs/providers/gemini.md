# Gemini CLI worker adapter

The Gemini adapter runs the native `gemini` CLI as an ACP server
(`gemini --acp`) through the generic ACP adapter in
`internal/workers/acp`. It is **not live-verified**: the adapter has a
positive sign-in check, but no pinned CLI version has yet passed a live run
with a real account. This matches
[docs/specs/workers.md](../specs/workers.md): unknowns stay unknown, and no
transport or account mode is enabled by default.

Checked 2026-12-01 against the upstream `google-gemini/gemini-cli` docs, and
on 2026-12-02 against the published `@google/gemini-cli@0.71.1` and
`@google/gemini-cli-core@0.71.1` packages (the version pinned in
`deploy/worker-image/package.json`).

## Transport choice

ACP is selected over headless mode. The ACP page documents the start flag, the
JSON-RPC-over-stdio protocol, and the method names. The headless page documents
the output modes and event type names, but not their field schemas, so a
headless parser would rest on assumptions. Headless remains a fallback only
after its JSONL schema is verified against a pinned build.

## What official documentation confirms

- **Version:** `gemini --version` (alias `-v`) prints the CLI version and exits
  ([CLI reference](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/cli-reference.md)).
- **ACP mode:** `gemini --acp` starts JSON-RPC 2.0 over stdio. Documented
  methods are `initialize`, `authenticate`, `newSession`, `loadSession`,
  `prompt`, `cancel`, `setSessionMode`, and `unstable_setSessionModel`
  ([ACP mode](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/acp-mode.md)).
- **Headless:** `-p/--prompt` and `--output-format text|json|stream-json`.
  Stream events are named `init`, `message`, `tool_use`, `tool_result`,
  `error`, and `result`. Exit codes are 0, 1, 42 (input error), and 53 (turn
  limit) ([headless reference](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/headless.md)).
- **Approval and sandbox:** `--approval-mode default|auto_edit|yolo|plan` and
  `--sandbox` ([CLI reference](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/cli-reference.md)).
- **Models:** `--model` aliases `auto`, `pro`, `flash`, and `flash-lite`
  ([CLI reference](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/cli-reference.md)).
- **Sign-in options:** Login with Google (the docs say AI Pro and AI Ultra
  subscribers use their subscription account), `GEMINI_API_KEY` (AI Studio),
  and Vertex AI or ADC variables
  ([authentication](https://google-gemini.github.io/gemini-cli/docs/get-started/authentication.html)).

## Confirmed in the 0.71.1 source

These facts come from the 0.71.1 npm packages, not from documentation, so
recheck them when the pinned version changes.

- **ACP flag.** `--acp` starts ACP mode; `--experimental-acp` is a deprecated
  alias. `initialize` returns `agentInfo.version`, `loadSession: true` and the
  auth methods `oauth-personal`, `gemini-api-key`, `vertex-ai` and a gateway
  method.
- **ACP sign-in.** `session/new` and `session/load` require
  `security.auth.selectedType` in the user settings
  (`~/.gemini/settings.json`). Without it they fail with ACP `auth_required`
  (`-32000`). Unlike headless `-p` mode, ACP does not fall back to auth
  inferred from the environment (for example `GEMINI_API_KEY`). It then loads
  the selected credentials (`refreshAuth`), and a failure is also
  `auth_required`. ACP `authenticate` only writes `selectedType` into the user
  settings. This is why a headless prompt could succeed while every ACP
  session failed with `auth_required`.
- **Startup auth.** In ACP mode the CLI also authenticates `selectedType` when
  it starts. With `oauth-personal` selected but no usable token and no
  browser, it runs the interactive user-code flow on stdio: it prints the
  sign-in URL to stdout and reads JSON-RPC lines from stdin as authorization
  codes. That corrupts the ACP stream (MuniBot would report
  `output_protocol_invalid`), so MuniBot never launches an account whose
  stored Google login has no refresh token (see below).
- **Credential storage.** The home is `GEMINI_CLI_HOME` or the OS home
  directory (`HOME`). Login with Google stores its token in plaintext at
  `~/.gemini/oauth_creds.json` (unless
  `GEMINI_FORCE_ENCRYPTED_FILE_STORAGE=true` selects the keychain), the
  active account email in `~/.gemini/google_accounts.json`, and settings in
  `~/.gemini/settings.json`.
- **Refresh.** When the access token is refreshed, the CLI merges the new
  fields into `oauth_creds.json` (keeping `refresh_token`) and writes it with
  a temporary file and rename in `~/.gemini`, so the home must be writable.
  Google does not rotate the refresh token on refresh, so a session's
  refreshed copy never needs to be written back to the stored login.
- **API key.** `gemini-api-key` reads `GEMINI_API_KEY` from the environment.
- **Browser.** `NO_BROWSER=true` stops the CLI opening a browser.

## Conflicts and unknowns

| Fact | Status | Effect on this adapter |
|---|---|---|
| ACP start flag | **Confirmed for 0.71.1:** `--acp`; `--experimental-acp` is a deprecated alias | The adapter passes `--acp`. |
| Sign-in check | **Confirmed for 0.71.1:** there is no status command; ACP `session/new` loads the selected credentials and returns `auth_required` when signed out | `VerifySignIn` runs `initialize` and `session/new` (no prompt). See [Sign-in check](#sign-in-check). |
| Subscription vs metered billing for each sign-in mode, and for ACP runs | **Unverified** | Nothing is inferred. Subscription billing is not claimed. |
| `GEMINI_API_KEY` in the allowlist | Routes to metered API billing if used | The default allowlist is `PATH` only. `serve` adds `GEMINI_API_KEY` only for an account whose own settings select `gemini-api-key`. |
| ACP session model selection | `unstable_setSessionModel` is documented, but the mapping to MuniBot model IDs is unverified | Not used. Only models listed in `Config.Models` (from configured routes) are accepted, and the session's model is passed as `--model <id>` when the ACP process starts. Without `Models`, requests with a model are refused. |
| Permission requests and pause in ACP | Unverified. Reported as `Unknown` on purpose. Policy that requires mediation fails closed. | The ACP adapter still pauses on permission requests, but MuniBot does not treat that as verified. |
| Approval mode and sandbox under ACP | `--approval-mode default` is forced. Its ACP behavior and `--sandbox` are unverified. | Recorded as `ControlLimits`. |
| Cancellation completion bound | Unverified | Uses the ACP adapter's cancel grace and teardown defaults. |
| Resume | `loadSession` is documented; `resume` semantics are not | The adapter offers resume only when the agent advertises it. |
| Usage and quota signals | Headless `stats` exists in JSON output; ACP usage and quota signals are unverified. A 429 whose data has `reason: QUOTA_EXHAUSTED` maps to `quota_exhausted`, and any other 429 maps to `rate_limited`. Both the 429 code and the reason string are unverified against Gemini. | Usage is reported as unknown. Throttling is mapped only through this rule. |
| Credential storage location and refresh | **Confirmed for 0.71.1:** `~/.gemini/oauth_creds.json`, refreshed in place; the home must be writable | Every launch sets `HOME` to the account's provider home. Sandboxes seed a writable home from the stored login. |
| Pinned versions | 0.71.1 source checked; no live run yet | Pinned versions are required by `New`. |

## Isolation, approvals and throttling

- **Provider home.** `Config.ProviderHome` is required. It must be an existing
  absolute directory dedicated to one account. Each launch runs
  `/usr/bin/env HOME=<ProviderHome> NO_BROWSER=true <pinned cli> --approval-mode default --acp`,
  so the child HOME is the provider home and no browser is opened. Only the
  pinned executable can be launched. `EnvAllowlist` names host variables
  (default `PATH`).
- **Sandbox home.** A sandbox's credential mount is read-only, but Gemini
  writes refreshed tokens and session state under `~/.gemini`. With
  `Config.CredentialDir` (the mount), each launch first runs a small
  `/bin/sh` step that copies `.gemini/oauth_creds.json`,
  `google_accounts.json` and `settings.json` from the mount into the
  writable tmpfs home (mode `0600`, `umask 077`). It skips missing files and
  symlinked files, refuses a symlinked source or destination `.gemini`, and
  fails the launch on a file over 64 KiB. Nothing is written back: the
  refresh token does not rotate, so the stored login stays valid.
- **Approvals.** `--approval-mode default` is fixed. Permission mediation is
  reported `Unknown`, so a policy that requires it is refused. Enable it only
  after it is verified on the pinned build.
- **Throttling.** ACP JSON-RPC `429` maps to `rate_limited`. A `429` whose data
  has `reason: QUOTA_EXHAUSTED` maps to `quota_exhausted`. Both are unverified
  against Gemini. The adapter never inspects error text.

## Sign-in check

With `VerifySignIn`, the account check has two steps. Neither sends a prompt,
so neither has a model cost.

1. **Stored login (no launch).** With `Config.LoginHome` (the daemon-side
   account home; `serve` passes `home_dir`), MuniBot reads
   `.gemini/settings.json` (JSON with comments) and, for `oauth-personal`,
   `.gemini/oauth_creds.json`, without following symlinks and at most 64 KiB
   each. No selected type, a Google login without a `refresh_token`, or
   `gemini-api-key` without a forwarded, non-empty `GEMINI_API_KEY` is
   signed out (`Unsupported`), and the CLI is not started for the check.
   Every launch (probes and sessions) is also refused with
   `authentication_required` while Login with Google is selected without a
   refresh token, or the settings cannot be read, because the CLI would run
   its interactive sign-in on the ACP stream.
2. **CLI confirmation.** The CLI runs `initialize` and `session/new` in the
   account's home (the seeded sandbox home or the host provider home).
   Success is a positive sign-in. `auth_required` is signed out. Anything
   else, including a timeout or a token Google rejects, is `Unknown`, which
   fails closed. Agent output is never included in errors.

A positive result is cached per account and CLI version for
`Config.AuthCacheTTL` (default 10m) and dropped on an authentication error.

**Sign in an account.** Run `gemini` once with `HOME=<home_dir>` and choose
Login with Google, or put
`{"security":{"auth":{"selectedType":"oauth-personal"}}}` in
`<home_dir>/.gemini/settings.json` next to an `oauth_creds.json` from another
login. Keep the default plaintext file storage; a keychain login cannot be
copied into a sandbox. For the metered API key route, select
`gemini-api-key` in that account's settings and set `GEMINI_API_KEY` in the
daemon's environment. A Google login whose refresh token was revoked passes
step 1 and fails step 2 as `Unknown` (the CLI falls back to the interactive
flow); sign in again.

## Enabling the adapter

Complete this checklist before the worker can be selected:

1. Pin the absolute executable path and the exact version that passed the ACP
   contract suite (`acp.Verification.CLIVersions`, `TestedRange`, and `At`).
   Create the account's provider home and pass it as `ProviderHome`.
2. Sign in the account (see [Sign-in check](#sign-in-check)) and set
   `VerifySignIn` (or supply your own `AuthCheck`).
3. Run the opt-in smoke test. It asserts the exact CLI version, ACP support,
   and a positive account check. It sends no prompt.

   ```sh
   MUNIBOT_SMOKE=1 \
   GEMINI_SMOKE_EXECUTABLE=/absolute/path/gemini \
   GEMINI_SMOKE_CLI_VERSION=<pinned version> \
   GEMINI_SMOKE_CREDENTIAL_REF=<non-secret account reference> \
   GEMINI_SMOKE_PROVIDER_HOME=/absolute/path/to/provider-home \
   go test ./internal/workers/providers/gemini -run TestSmokeCapabilities -v
   ```

   The sign-in check times out after `Config.ProbeTimeout` (default 25s,
   capped at `StartupTimeout`); raise it for a cold start.

   The end-to-end live test (`MUNIBOT_LIVE_PROVIDERS=gemini`, see
   [development](../development.md)) runs Gemini as planner, implementer and
   reviewer in Docker sandboxes. It needs `MUNIBOT_LIVE_GEMINI_AUTH` (a Google
   login) or `MUNIBOT_LIVE_GEMINI_API_KEY`, and skips Gemini without them.

4. Record the date, CLI version, account mode (not identity or secrets), and
   the verified claims on the issue.

The unit tests (`go test ./internal/workers/providers/gemini`) use the
in-process ACP fake and never start the real CLI or use credentials.

## Verification status

- ACP contract suite (`contracttest.Run`): passes offline against the fake ACP
  peer.
- Real 0.71.1 CLI, offline: a home with no settings reports authentication
  `Unsupported` without a session.
- Live CLI verification with a signed-in account: **not performed** (no
  Gemini credentials were available).
