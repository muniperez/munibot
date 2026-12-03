# Grok Build worker adapter

The Grok adapter invokes the native `grok` CLI in its documented headless mode
(`grok --prompt-file ... --output-format streaming-json`). It is
**unverified and unavailable to registry selection** until the assumptions
below are tested against a pinned CLI release and a disposable account. It does
not use ACP in this release.

## What official documentation confirms

Checked 2026-12-01 against the Grok Build CLI reference and headless guide
(`docs.grok.com/build/cli/reference` and
`crates/codegen/xai-grok-pager/docs/user-guide/14-headless-mode.md` in
`xai-org/grok-build`):

- `grok version` prints version information. `grok login` (with
  `--device-auth` for headless hosts) and `grok logout` manage credentials.
  There is no documented authentication-status command.
- `--prompt-file <PATH>` triggers headless mode, as does `-p`/`--single`.
  `-p` takes the prompt as its value, so it must not be combined with
  `--prompt-file`.
- `--output-format streaming-json` emits newline-delimited records tagged by
  `type`: `text`, `thought`, `tool_call`, `tool_call_update`, `usage`, `plan`,
  `available_commands`, `end`, and `error`. `end` is documented as the last
  event, with `stopReason` and `sessionId`. The documented stop reasons are
  `end_turn`, `max_tokens`, `max_turn_requests`, `refusal`, and `cancelled`.
- `--permission-mode <MODE>` (documented; `bypassPermissions` enables always-approve). `--allow`, `--deny`, `--sandbox`, `--tools`, `--disallowed-tools`, and `--max-turns` are also documented.
- `--session-id <UUID>` creates a session with a chosen ID, and `-r`/`-c`
  resume one. The adapter does not enable resume.
- `grok agent stdio` runs Grok as an ACP agent over stdin/stdout. This is
  documented, but the ACP adapter is not used here, so ACP is not verified for
  this worker.
- `--no-auto-update` disables update checks for a session.

## Explicit assumptions; not verified

These are isolated in the provider hooks and must be confirmed before enabling
the adapter:

1. `grok auth status --json` exists, is read-only, and returns JSON with
   `version` and boolean `authenticated` fields. No official page documents
   this command. The probe fails closed on errors, malformed output, missing
   fields, and unauthenticated status. `grok version` is the documented
   version command, but its output format is not documented, so it is not used.
2. `--prompt-file /dev/stdin` is accepted on the target POSIX hosts. The docs
   document a file path only. The adapter keeps the prompt and acceptance
   criteria out of process arguments.
3. The `streaming-json` record shapes used here (`text.data`, `tool_call`
   `toolName`/`title`, `usage.input_tokens`/`output_tokens`, `end.stopReason`,
   `end.sessionId`, and `error.message`) match the documented format. The
   examples in the docs have not been exercised against a live binary.
4. `usage` records are per model response, not cumulative. Their
   `input_tokens` count uncached input only, so they are not a bill. Cost
   (`total_cost_usd`) is available only on `end`, which the adapter does not
   yet map, and cost is absent for some billing paths.
5. The probe's environment allowlist is empty by default. The credential
   environment variable name is not documented, so an operator must supply it
   explicitly. Stored credential location and its isolation from other
   accounts are not verified; the docs mention no isolated provider home.
6. A configured `CLIVersion` is an exact operator pin compared to the probe's
   `version` value. It is not a tested compatibility claim.

Resume is not enabled. Permission requests and pause are reported unsupported
because the adapter runs in Grok's default permission mode, not the allow-all
mode. Quota, rate-limit signals, sandbox controls,
and tool controls remain unknown. The effect of killing the local process on
provider-side work is not verified.

## Verification gate

`Verification.At` and `Verification.TestedRange` are deliberately unset.
`workers.Registry` therefore refuses to select Grok even if its probe succeeds.
Do not populate verification metadata until all of the following are recorded
on the verification issue for a pinned release:

- the exact `grok version` output and the pinned version string;
- a confirmed `auth status --json` contract, or a replacement probe;
- confirmed `--prompt-file /dev/stdin` behavior and `streaming-json` record
  shapes from real output, with redacted fixtures;
- a confirmed credential isolation model and a disposable account;
- how Grok's default permission mode behaves in headless runs (whether it
  denies or hangs when approval is needed) and whether a mediated allow-rule
  set is needed; the effect of this on MuniBot's approval policy;

Real-provider tests are not part of the default suite. They run only with
`MUNIBOT_SMOKE=1` on a host with a disposable account.

## Configuration

Create a worker only with an absolute executable path, a pinned version, and a
non-secret credential reference. The value of any credential is supplied by the
operator's process or secret mechanism and is never part of worker arguments or
requests. Prompts and acceptance criteria are sent on stdin only.

The adapter runs `grok` in its default permission mode with no allow rules.
Tool executions that need approval are expected to be denied, not
auto-approved. This is not a substitute for MuniBot's task sandbox or
permission policy. Keep broad credentials away from untrusted repository code.
