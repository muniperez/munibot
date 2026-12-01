# Worker adapters

The [worker specification](../../docs/specs/workers.md) defines the behavior.
This package owns provider-neutral types and uses no orchestration or provider
SDK types. The control plane authorizes each `StartRequest`, owns durable
attempts, and decides whether and how to retry.

- Register each configured provider/transport as a `Registration`. A `Worker`
  represents one transport and account; compose a registry for the relevant
  account configuration. The registry does not probe unrelated registrations.
  `Select` checks live account readiness and exact CLI/adapter (and ACP SDK)
  verification. Only an ACP compatibility failure allows the configured
  headless mode; a failure after selection never switches routes. OpenCode
  requires an explicitly uncovered model and no selected native provider.
- Record the returned `Selection` metadata and use its actual provider,
  transport, and canonical model in `StartRequest`. Set the task role; a zero
  approval mode means `none` but does not disable permission policy. Unknown
  capabilities never satisfy policy requirements. No provider is registered or
  verified by default.
- Scope the start/resume context to the life of the attempt and drain `Events`
  until the channel closes, including on cancellation. Emit one terminal
  `EventSessionFinished`, with any typed error. Bound and sanitize normalized
  events before emitting, and redact again before persistence. `Error.Cause`
  supports local Go error inspection but is not safe to persist.
- Save the exact `SessionReference` with the prior attempt. Resume continues
  the same session ID with increasing event sequences and a new durable
  attempt ID. Adapters that cannot restore the account, runtime, workspace,
  and conversation must return a typed resume error, not start fresh.
- `Launcher` is the stdio process port shared by host and sandbox launchers.
  `LocalLauncher` takes a pinned absolute executable and passes only explicitly
  allowlisted, non-secret environment values. It stops the host process group
  on cancellation; it does not isolate files or credentials or guarantee
  cleanup of detached descendants or provider-side actions. Use a sandbox
  launcher for isolation.

Run `contracttest.Run(t, factory)` against deterministic CLI or protocol
fixtures. The fixture can verify process cleanup, arguments, environment,
and peer interactions beyond normalized event assertions. Keep provider
smoke tests opt-in. The in-memory `fake` worker exercises the same suite
and can replay synthetic events without running a process.
