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
| `Probe` | Reads the version and authentication state from the `initialize` result. If no probe reports `Supported`, authentication stays Unknown and the registry won't select the worker. |
| `Features`, `Models`, `*Signals`, `ControlLimits` | Verified capability overrides. An override can't turn resume on if the agent doesn't advertise it. |
| `ConfigureSession` | Runs after `session/new` or resume, before the prompt. Use it for model or mode selection. |
| `ClassifyError` | Maps provider-specific JSON-RPC error codes, such as quota or rate limits, to contract error kinds. |
| `Redact` | Extra redaction applied to all emitted text. |
| Timeouts and limits | Startup timeout, cancel grace, permission timeout, maximum line size, and maximum text size. |

## Behavior

- **Capabilities.** Each call runs `initialize` against a fresh process, runs
  the probe, then shuts the process down. Results aren't cached.
- **Sessions.** The ACP session ID is the `workers.SessionID`. Resume uses
  `session/resume` if the agent advertises it, and `session/load` otherwise.
  History replayed by `session/load` isn't emitted.
- **Permissions.** Every ACP permission request is treated as required and
  pauses the session. Allow picks the agent's `allow_once` option and never
  `allow_always`. Deny, expiry, or an unrecognized option set stops the
  session with `permission_denied`.
- **Client capabilities.** The adapter advertises no filesystem, terminal, or
  elicitation support. Those requests get `method not found`.
- **Event normalization.** Message chunks become assistant messages. Thoughts
  and plans become progress. Tool calls become tool activity, with only the
  name, kind, and status. Raw tool input and output and `_meta` are never
  copied. Text is converted to valid UTF-8, control characters are removed, it
  is redacted, and it is truncated.
- **Errors.** Provider error messages and data never appear in diagnostics.
  Only the numeric code is kept, in `ProviderCode`. Malformed or oversized
  stdout lines end the session with `output_protocol_invalid`.
- **Cancellation.** The adapter sends `session/cancel`. If the turn hasn't
  ended after `CancelGrace`, it kills the process. Cancelled results always
  report `CleanupUncertain`.

## Testing

`acptest` provides an in-process fake ACP agent that implements
`workers.Launcher`. It runs no CLI, uses no network, and needs no credentials.
Script turns with `acptest.Options.Turn`. `acp_test.go` shows how to run the
`contracttest` suite against it.
