# ACP worker adapter

Package `acp` implements the `workers.Worker` contract for provider CLIs that
speak the [Agent Client Protocol](https://agentclientprotocol.com) over stdio.
The adapter uses [`github.com/coder/acp-go-sdk`](https://github.com/coder/acp-go-sdk).
Provider adapters (#36–#42) build an `acp.Config` and call `acp.New`. They don't
reimplement the protocol.

## Provider hooks

| Field | Purpose |
|---|---|
| `Provider`, `CredentialRef` | The worker identity and opaque account reference. Requests must match them. |
| `Executable`, `Args` | Absolute CLI path and fixed ACP-mode arguments, such as `--acp`. |
| `RequestArgs` | Per-request arguments, such as a model flag. They must not contain secrets. |
| `EnvAllowlist` | Variable names the provider needs. They're merged with the request's allowlist. |
| `ProbeDir`, `Launcher` | Working directory for capability probes, and the process launcher (`workers.LocalLauncher` by default). |
| `Verification` | CLI versions, tested range, and date of a recorded live verification. Without these, the runtime is reported Unknown and sessions fail with `transport_unavailable`. |
| `Probe` | Required. Runs before every capability report, start, and resume. It gets a `ProbeInput` (the `initialize` result, the configured `CredentialRef`, and the working directory) and returns the CLI version, the authentication state, and the `CredentialRef` it confirmed. Sessions start only when the probe reports `Supported` for exactly the configured account and a verified CLI version. Unknown gives `auth_required`. Any other account gives `auth_rejected`. |
| `SessionIDKey` | A secret of at least 32 bytes that seals native ACP session IDs into opaque `acp-` IDs. Resume is only offered when it's set. Without it, IDs are random `acpr-` values. |
| `Features`, `Models`, `*Signals`, `ControlLimits` | Verified capability overrides. An override can't turn resume on if the agent doesn't advertise it. |
| `ConfigureSession` | Runs after `session/new` or resume, before the prompt. Use it for model or mode selection. |
| `ClassifyError` | Maps provider-specific JSON-RPC error codes, such as quota or rate limits, to contract error kinds. |
| `Redact` | Extra redaction applied to all emitted text. |
| Timeouts and limits | Startup timeout, cancel grace, permission timeout, teardown timeout (default 2s), maximum line size, and maximum text size. |

## Behavior

- **Capabilities.** Each call runs `initialize` against a fresh process, runs
  the probe, then shuts the process down. Results aren't cached.
- **Sessions.** Native ACP session IDs and tool call IDs never leave the
  adapter. Events carry the sealed opaque session ID, and tool events carry a
  per-session alias (`tool-N`). Resume uses
  `session/resume` if the agent advertises it, and `session/load` otherwise.
  History replayed by `session/load` isn't emitted.
- **Permissions.** Every ACP permission request is treated as required and
  pauses the session. Allow picks the agent's `allow_once` option and never
  `allow_always`. Deny, expiry, or an unrecognized option set stops the
  session with `permission_denied`. The expiry timer starts before the event
  is delivered, and expiry and cancellation are checked again before an allow
  is sent. A turn that ends with an unanswered permission request fails.
- **Client capabilities.** The adapter advertises no filesystem, terminal, or
  elicitation support. Those requests get `method not found`.
- **Event normalization.** Message chunks become assistant messages. Thoughts
  and plans become progress. Tool calls become tool activity, with only the
  name, kind, and status. Raw tool input and output and `_meta` are never
  copied. Text is converted to valid UTF-8, control characters are removed, it
  is redacted, and it is truncated.
- **Errors.** Provider error messages and data never appear in diagnostics.
  Only the numeric code is kept, in `ProviderCode`. Malformed or oversized
  stdout lines, and responses without exactly one result or error object (for
  example a `null` resume result), end the session with
  `output_protocol_invalid`.
- **Completion.** Success is decided only after the final usage is counted
  against the output limit, all permission requests are resolved, and every
  reply to the agent was written.
- **Backpressure.** The event channel reserves its last slot for the terminal
  event. Cancel and Close never block on a consumer that isn't reading.
- **Cancellation.** The adapter sends `session/cancel`. If the turn hasn't
  ended after `CancelGrace`, it kills the process and force-closes its pipes,
  so a descendant holding stdout open can't stall the turn. Reaping is bounded
  by `TeardownTimeout`. If it runs out, the result reports
  `CleanupUncertain`. Cancelled results always report `CleanupUncertain`.

## Testing

`acptest` provides an in-process fake ACP agent that implements
`workers.Launcher`. It runs no CLI, uses no network, and needs no credentials.
Script turns with `acptest.Options.Turn`. `acp_test.go` shows how to run the
`contracttest` suite against it.
