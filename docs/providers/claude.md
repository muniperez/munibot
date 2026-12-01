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
  provider home; `auth status` reports it as `configDirectory` (v2.1.268+).
  `ANTHROPIC_API_KEY` overrides the subscription login and
  `CLAUDE_CODE_OAUTH_TOKEN` takes precedence over stored credentials.
- `--setting-sources user` limits settings to user scope, and
  `--strict-mcp-config --mcp-config '<json>'` ignores `.mcp.json` and other
  configured servers. Under `-p`, repository hooks, `env`, `apiKeyHelper` and
  `.mcp.json` servers otherwise run with no trust prompt.
- SIGTERM exits 143 without recording a result for the in-flight turn.

## Capability record

| Capability | Status |
|---|---|
| Transport | `claude-stream-json` (headless) |
| Authentication | positive `loggedIn` from `auth status` **and** `configDirectory` equal to `Config.ConfigDir`; otherwise unavailable |
| Account isolation | every process runs under `env CLAUDE_CONFIG_DIR=<dir> HOME=<dir>`; `ANTHROPIC_*`, `CLAUDE_*`, `AWS_*`, `GOOGLE_*`, `HOME` cannot be inherited; no host fallback |
| Repo-supplied code | `--setting-sources user` plus empty strict MCP config; repo hooks and `.mcp.json` do not load |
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

- **Verification entry**: left empty. `workers.Registry` will not select this
  worker until the composer passes `Config.Verification` recorded from a live
  smoke run of the exact pinned release. The documentation review (2026-12-01)
  is not such a record.
- Billing and terms for subscription-covered headless use, and whether
  `claude -p` on a Pro/Max login is permitted for this automation: **unknown**.
- Whether `session_id` from `system/init` is accepted by `--resume` after a
  process kill, and cancellation semantics beyond SIGTERM: **unknown**.
- Residual repo content: project skills/CLAUDE.md are still read from the
  worktree as prompt context; whether `--setting-sources user` also blocks every
  repo-supplied executable path (plugins, subagent hooks) is **unknown**.
  `--bare` would avoid more but ignores subscription login.
- `--setting-sources`/`--mcp-config` behavior is from documentation only.
- Stream-json fields are parsed leniently; unknown record types are ignored.

## Smoke test

```sh
MUNIBOT_SMOKE=1 MUNIBOT_CLAUDE_BIN=$(command -v claude) MUNIBOT_CLAUDE_VERSION=2.1.318 \
  CLAUDE_CONFIG_DIR=/absolute/path/to/isolated/home \
  go test ./internal/workers/providers/claude -run Smoke -v
```

CI never runs it. Credentials live only in the isolated config directory.
