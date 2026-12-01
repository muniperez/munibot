# Claude Code worker adapter

`internal/workers/providers/claude` runs the native `claude` CLI through the
generic headless adapter (`claude -p --output-format stream-json`). The composer
registers `claude.New(Config)` with `workers.Registration{Transport:
claude.Transport}`; this package does not touch the registry.

## Transport decision

Headless, not ACP. Anthropic's documentation describes Claude Code's
programmatic surface as `claude -p` and the Agent SDK; it documents no native
ACP server for the CLI. ACP would need a separate third-party bridge, which this
adapter does not assume.

## Verified from documentation (checked 2026-12-01)

Sources: [headless](https://code.claude.com/docs/en/headless),
[CLI reference](https://code.claude.com/docs/en/cli-reference),
[env vars](https://code.claude.com/docs/en/env-vars),
[Agent SDK TypeScript reference](https://code.claude.com/docs/en/agent-sdk/typescript).

- `claude --version` prints `X.Y.Z (Claude Code)`. `claude auth status` prints
  JSON (`loggedIn`, `authMethod`, ...) and exits 1 when logged out. The JSON
  has no version, so the adapter's probe runs both commands.
- `-p` reads the prompt from stdin when no prompt argument is given; the task
  and acceptance criteria therefore never appear in process arguments.
- `--output-format stream-json --verbose` emits `system` (`init`, `api_retry`),
  `assistant`, `rate_limit_event` and `result` records carrying `session_id`.
  The `result` carries `subtype`, `is_error`, `usage`, `total_cost_usd`.
- `--permission-mode acceptEdits` auto-approves file edits;
  `--permission-prompts none` (v2.1.259+) denies anything else instead of
  prompting. `--allowedTools` pre-approves listed tools.
- `--resume <session_id>` continues a stored session; `--model` selects a model.
- `CLAUDE_CONFIG_DIR` relocates all settings and history, giving the isolated
  provider home. `CLAUDE_CODE_OAUTH_TOKEN` is an alternative for automation.
  `ANTHROPIC_API_KEY`, when present, overrides the subscription login, so it is
  not in the default environment allowlist.
- SIGTERM exits 143 without recording a result for the in-flight turn.

## Capability record

| Capability | Status |
|---|---|
| Transport | `claude-stream-json` (headless) |
| Authentication | positive `loggedIn` from `auth status`, required |
| Version | exact pins in `Config.CLIVersions`; unpinned versions are unavailable |
| Permission requests / pause | **unsupported**: unresolved requests are denied, never mediated |
| Resume | enabled only with `Config.SessionIDKey`; **unknown** until smoke-tested |
| Usage | tokens plus `total_cost_usd`, reported as an estimate (not billing) |
| Rate limits | `rate_limit_event` (rejected) and `api_retry` with `rate_limit`; quota is unknown |
| Tool controls | allowed-tool list; others unknown |
| Sandbox controls | unsupported by this adapter |

Defaults: approval mode `none` and the other modes run identically; plan and
publish approval are manager-side decisions made before a session starts. The
default allowed tools are `Read, Edit, Write, Glob, Grep`. Shell access is opt-in
through `Config.AllowedTools` with narrow patterns such as `Bash(go test *)`.

## Unknown / unverified

- **Verification entry**: `VerifiedAt` is the date of the documentation review,
  and `TestedRange` says so. No live CLI run happened in CI. Run the smoke test
  (below) on each pinned release before relying on it.
- Billing and terms for subscription-covered headless use, and whether
  `claude -p` on a Pro/Max login is permitted for this automation: **unknown**.
- Whether `session_id` from `system/init` is accepted by `--resume` after a
  process kill, and cancellation semantics beyond SIGTERM: **unknown**.
- Hooks and MCP servers in a worktree load under `-p` without trust prompts
  (documented). `--bare` would avoid this but ignores subscription login.
- Stream-json fields are parsed leniently; unknown record types are ignored.

## Smoke test

```sh
MUNIBOT_SMOKE=1 MUNIBOT_CLAUDE_BIN=$(command -v claude) MUNIBOT_CLAUDE_VERSION=2.1.318 \
  CLAUDE_CONFIG_DIR=/path/to/isolated/home \
  go test ./internal/workers/providers/claude -run Smoke -v
```

CI never runs it. Credentials live only in the isolated config directory.
