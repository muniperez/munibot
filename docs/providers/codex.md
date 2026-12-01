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
sandbox. `login status` must identify a ChatGPT login; API-key login is rejected
to avoid silently using an API-billed route. This verifies only the local CLI
mode and does not prove that account entitlements remain valid for a future run.
`CODEX_API_KEY` and `OPENAI_API_KEY` are rejected from the environment
allowlist.

The adapter passes prompts through stdin and uses `--sandbox workspace-write`
with `-c 'approval_policy="never"'`; Codex CLI 0.172.0 does not accept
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
| Workspace write sandbox | Supported | Uses documented `--sandbox workspace-write` |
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
