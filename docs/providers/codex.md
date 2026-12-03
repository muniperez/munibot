# Codex CLI worker

MuniBot uses Codex CLI's documented headless `codex exec` interface (`codex-exec`
transport), not ACP. The provider's public docs describe JSONL events and
headless execution; this adapter makes no ACP compatibility claim.

## Configuration and security

Register `codex.New(codex.Config{...})` under the returned worker's
`codex.Transport`. Set an absolute `Executable`, pin
`CLIVersion: codex.VerifiedCLIVersion`, and provide an opaque `CredentialRef`.
The pinned CLI release is `0.172.0`; every other version fails closed until
the adapter is updated and verified.
Optional `Models` entries are operator-declared model IDs and aliases to use
with `--model`; add only models verified for the configured account. The
adapter does not query the account's model catalog, and reports configured
identities as non-authoritative. Without entries, registry selection works
only when no explicit model was requested.

Set `Config.Home` to a dedicated, isolated provider home containing the
operator's login state. Every probe and session then runs as
`/usr/bin/env CODEX_HOME=<Home> codex ...`, and `CODEX_HOME` is never taken
from the launcher's environment (`munibot serve` does this). Without `Home`,
`CODEX_HOME` is required in both the configured and per-request environment
allowlists. Credentials are not passed in arguments or task
requests. The composer must mount that home with the narrowest feasible access
and restrict network egress; a coding agent may read and exfiltrate credentials
available to its process. Never mount a shared operator home into a task
sandbox. `login status` must report a login stored in the home: ChatGPT, or an
API key saved with `codex login --with-api-key` (an explicit operator choice of
an API-billed route). This verifies only the local CLI mode and does not prove
that account entitlements remain valid for a future run. `CODEX_API_KEY` and
`OPENAI_API_KEY` are rejected from the environment allowlist, so a key in the
daemon's environment is never passed into a sandbox.

Codex writes state under `CODEX_HOME`, so the home must be writable. A ChatGPT
login also refreshes and rotates its tokens there. When `Home` is a separate
writable directory inside the launcher (a sandbox's tmpfs), set
`Config.CredentialDir` to the daemon-side account directory. Each launch then
reads `CredentialDir/auth.json` with `O_NOFOLLOW` relative to the opened
directory, requires a regular file (checked with `fstat` on the opened file),
reads at most 32 KiB, and sends it on stdin to a small `/bin/sh` script. The
script writes it to a fresh `Home/auth.json` before it runs the CLI, so the
login never appears in arguments. For sessions, the script prints a random
marker line and the session's `auth.json` (only a regular file, never through a
symlink) on stdout after the CLI exits. That happens in the same process,
before teardown. The adapter strips this trailer before the output parser,
then writes it back only if all of these hold:

- it is a JSON object with an `OPENAI_API_KEY` or `tokens.access_token` and
  `tokens.refresh_token`, at most 32 KiB;
- the session changed it;
- the stored file still equals the session's seed (compare-and-swap), so a
  stale copy never overwrites a newer operator login.

The write is a `0600` temporary file renamed in the same directory, and never
writes through a symlink. `munibot serve` uses this for sandboxes.

A rotated refresh token invalidates the old one, so concurrent sessions on one
login could log the account out. Set `Config.SessionLock` to one
`codex.NewAccountLock()` shared by every adapter for the account. The lock is
held from a session's launch until its process is confirmed stopped, and the
write-back happens before release. When `Config.CleanupUncertain` classifies
the `Wait` error as uncertain, or `Wait` fails after a failed `Kill`, the lock
stays held and the adapter keeps retrying `Kill` (backing off to once a minute)
until one succeeds. A Docker sandbox kill succeeds once the container is
gone or stopped, so the lock is also released after recovery stops the
sandbox. Probes (`--version`, `login status`) are not serialized. The lock is
in-process only. See [operations](../operations.md) for the residual risk
after a restart.

The adapter passes prompts through stdin and uses `--sandbox workspace-write`
with `-c 'approval_policy="never"'`. With `Config.ContainerSandbox` it uses
`--sandbox danger-full-access` instead. `New` rejects this setting with a nil
or local launcher, and `munibot serve` sets it only for the Docker sandbox
launcher. The reasons: Codex's bubblewrap sandbox cannot create
namespaces in an unprivileged container, and the MuniBot container (read-only
root filesystem, dropped capabilities, egress proxy) is the isolation boundary. Codex CLI 0.172.0 does not accept
`--ask-for-approval` in `codex exec`. This setting controls Codex's own command
approval prompts; MuniBot's independent authorization and policy checks remain
in force. The headless protocol cannot pause for MuniBot permission decisions,
so permission mediation is unsupported and policy requiring it prevents
registry selection. Codex project configuration/MCP servers are not trusted by
this adapter. The control plane and sandbox remain responsible for
authorization and isolation.

Codex resume is enabled only when the composer supplies an operator-held
session-ID sealing key of at least 32 bytes. Keep the same isolated `CODEX_HOME`
and worktree for resume. Without that key, resume is disabled. The key is not a
provider credential and must not be stored in a repository or task prompt.

## Capability verification

| Capability | Status | Basis / limit |
|---|---|---|
| Headless JSONL events | Supported | `codex exec --json`; maps thread ID, agent messages, turn completion/failure, and token usage |
| Workspace write sandbox | Supported | Uses documented `--sandbox workspace-write`; `danger-full-access` inside a MuniBot Docker sandbox (`ContainerSandbox`) |
| Permission request/pause | Unsupported | Non-interactive command uses `-c 'approval_policy="never"'` |
| Resume | Supported only with session key | `codex exec resume <thread-id> -`; continuation still requires the same CLI home and worktree |
| Token usage | Supported when reported | Provider-reported `turn.completed` input/output token fields |
| Quota and rate-limit details | Unknown | Not inferred from text or exit status |
| Subscription billing, account entitlements, sandbox containment | Unknown | Not inferred from CLI login mode or these adapter tests |

The adapter intentionally has no `Verification` entry and is not default
selectable. Fixture tests and local `codex exec --help` checks do not replace a
live smoke against the pinned CLI. No live CLI or account smoke was performed
for this change. The opt-in test below runs one tiny real session; after it
passes, its operator must record the tested date/runtime and add verification
metadata before registry selection is enabled. This smoke does not establish
billing, entitlement, or sandbox guarantees.

## Official references

- [Codex CLI command reference](https://learn.chatgpt.com/docs/cli/reference) — `codex login status`, `--sandbox`, and approval flags.
- [Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode) — `codex exec`, stdin prompts, JSONL event shape, token usage, authentication behavior, and resume syntax.
- [Codex CLI releases](https://github.com/openai/codex/releases/tag/rust-v0.172.0) — pinned stable release.

These are documentation-based facts, not a claim that OpenAI officially supports
the adapter or ACP.

## Opt-in smoke probe

Install and authenticate the pinned Codex CLI in the isolated provider home,
then run:

```sh
MUNIBOT_SMOKE=1 CODEX_EXECUTABLE=/absolute/path/to/codex \
  go test ./internal/workers/providers/codex -run '^TestSmokeCodexSession$'
```

The smoke sends one short prompt and may incur provider usage. Default tests
use synthetic launcher fixtures and never invoke Codex.
