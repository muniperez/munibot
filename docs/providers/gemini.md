# Gemini CLI worker adapter

The Gemini adapter runs the native `gemini` CLI as an ACP server
(`gemini --acp`) through the generic ACP adapter in
`internal/workers/acp`. It is **unverified and unavailable to registry
selection** until a pinned CLI version passes the ACP contract suite and a
positive sign-in check is available. This matches
[docs/specs/workers.md](../specs/workers.md): unknowns stay unknown, and no
transport or account mode is enabled by default.

Checked 2026-12-01 against the upstream `google-gemini/gemini-cli` docs.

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

## Conflicts and unknowns

| Fact | Status | Effect on this adapter |
|---|---|---|
| ACP start flag | **Conflict:** `--acp` in the ACP page; `--experimental-acp` in the CLI reference | The adapter passes `--acp`. A build that rejects it fails at startup, which is fail-closed. Confirm the flag per pinned version before enabling. |
| Auth status command | **Unverified.** Official docs describe no status command. A third-party page mentions `gemini auth status`, which is not an official source. | The probe cannot positively confirm sign-in. `AuthCheck` is nil by default, so authentication is Unknown and sessions fail with `auth_required`. |
| Subscription vs metered billing for each sign-in mode, and for ACP runs | **Unverified** | Nothing is inferred. Subscription billing is not claimed. |
| `GEMINI_API_KEY` in the allowlist | Routes to metered API billing if used | The default allowlist is `HOME` only. Add API key variables only for an intentionally metered route. |
| ACP session model selection | `unstable_setSessionModel` is documented, but the mapping to MuniBot model IDs is unverified | No models are verified, so requests with a model are refused. |
| Permission requests and pause in ACP | Unverified | The ACP adapter treats every permission request as required. Behavior depends on the CLI. |
| Approval mode and sandbox under ACP | Unverified | Recorded as `ControlLimits`. Not used by this adapter. |
| Cancellation completion bound | Unverified | Uses the ACP adapter's cancel grace and teardown defaults. |
| Resume | `loadSession` is documented; `resume` semantics are not | The adapter offers resume only when the agent advertises it. |
| Usage and quota signals | Headless `stats` exists in JSON output; ACP usage and quota signals are unverified | Reported as unknown. No quota error codes are mapped. |
| Credential storage location and refresh | Unverified | Isolation depends on `HOME` pointing at the provider home. Writable state needs testing. |
| Pinned versions | None verified | Pinned versions are required by `New`. |

## Enabling the adapter

Complete this checklist before the worker can be selected:

1. Pin the absolute executable path and the exact version that passed the ACP
   contract suite (`acp.Verification.CLIVersions`, `TestedRange`, and `At`).
2. Supply `AuthCheck` only after a documented or otherwise verified positive
   sign-in check exists for that version.
3. Run the opt-in smoke test:

   ```sh
   MUNIBOT_SMOKE=1 \
   GEMINI_SMOKE_EXECUTABLE=/absolute/path/gemini \
   GEMINI_SMOKE_CLI_VERSION=<pinned version> \
   GEMINI_SMOKE_CREDENTIAL_REF=<non-secret account reference> \
   go test ./internal/workers/providers/gemini -run TestSmokeCapabilities -v
   ```

4. Record the date, CLI version, account mode (not identity or secrets), and
   the verified claims on the issue.

The unit tests (`go test ./internal/workers/providers/gemini`) use the
in-process ACP fake and never start the real CLI or use credentials.

## Verification status

- ACP contract suite (`contracttest.Run`): passes offline against the fake ACP
  peer.
- Live CLI verification: **not performed**. Gemini is not selectable until the
  checklist above is complete.
