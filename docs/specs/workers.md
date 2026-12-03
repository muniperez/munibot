# Worker adapter contract

**Status:** Proposed v1 design
**Tracking:** [issue #3](https://github.com/muniperez/munibot/issues/3)
**Architecture:** [MuniBot architecture](../architecture.md), tracked by [issue #1](https://github.com/muniperez/munibot/issues/1)

## Purpose and scope

Define one Go contract for running coding-agent sessions through the user's installed, authenticated native CLI. The adapter boundary must let the orchestrator use different providers without assuming their protocols, features, billing, or permissions are equivalent.

The preferred transport is ACP through [`coder/acp-go-sdk`](https://github.com/coder/acp-go-sdk) when a provider CLI and the pinned SDK version are verified to interoperate. An explicit provider-specific headless adapter is the fallback where ACP is unavailable or unsuitable. A fallback is a deliberate, recorded selection—not a hidden retry that changes the execution path.

This contract does not define manager planning policy, provider account setup, sandbox implementation, or the job database schema. Those remain control-plane, identity, and sandbox decisions. It does define what the worker boundary must expose so those components can enforce policy and recover jobs. The architecture spec's control plane owns durable state and orchestration; workers own only an individual CLI session.

## Normative language and facts

“MUST”, “MUST NOT”, “SHOULD”, and “MAY” express implementation requirements. Provider-specific behavior below is **unverified until tested against a pinned CLI release and documented**. Issue #3 identifies Grok Build and Muse Code as beta. Neither ACP support, headless behavior, subscription billing, resume support, nor isolation guarantees are inferred merely from a provider or CLI name.

The first-class native provider set is:

1. Claude Code
2. Codex CLI
3. Copilot CLI
4. Gemini CLI
5. Grok Build
6. Muse Code

OpenCode is an optional, additive model route only when a configured model is not covered by an available native CLI. It MUST NOT replace a selected native CLI because that CLI is missing, broken, unauthenticated, rate-limited, or incompatible. Direct API execution is out of scope for this contract and MUST NOT silently replace a native CLI.

## Ownership and session roles

The **manager** is the control-plane/orchestrator role described in [architecture](../architecture.md). It authenticates and authorizes requests, persists the job and plan, selects workers, evaluates permissions, owns retries and cancellation, and validates/publishes the result. It may use a worker session to plan or review, but its durable state is not the CLI conversation.

A **delegated worker session** performs one bounded task with an explicit task ID, repository/worktree, input, acceptance criteria, policy context, and resource limits. Its branch/worktree and session reference belong to that task attempt. The manager may start multiple independent sessions, but must serialize conflicting writes or give each worker a separate worktree. A worker cannot dispatch other workers, broaden its repository scope, approve its own permission requests, or mark the durable job complete.

Manager and delegated sessions use the same adapter contract and differ by caller-supplied role/context. Provider prompts and CLI capabilities do not grant control-plane authority. Session state is attempt-scoped; the manager's job and approval state remain authoritative.

## Go contract

The following is a semantic contract, not a requirement to match the SDK's exact types. ACP and headless adapters translate their native APIs/process output to these domain types. Keep provider-specific escape hatches out of the common path; narrowly scoped diagnostics may live in adapter metadata.

```go
type Worker interface {
    ID() ProviderID
    Capabilities(ctx context.Context) (Capabilities, error)
    Start(ctx context.Context, req StartRequest) (Session, error)
    Resume(ctx context.Context, req ResumeRequest) (Session, error)
}

type Session interface {
    ID() SessionID
    Events() <-chan Event
    RespondPermission(ctx context.Context, requestID string, decision PermissionDecision) error
    Cancel(ctx context.Context, reason CancelReason) error
    Close() error
}
```

`Start` creates a new, uniquely identified attempt and returns only after startup/authentication checks have either succeeded or produced a typed failure. `Resume` is an explicit operation, not an implicit retry; it MUST fail with `ErrResumeUnsupported` when the selected adapter cannot reliably continue the exact session. `StartRequest` and `ResumeRequest` MUST carry an already-authorized workspace/task context; adapters MUST NOT trust repository content or CLI output as authorization.

The caller drains `Events()` until the stream closes. Every started session eventually emits a terminal event (or returns a typed startup error), then closes its event stream. `Close` releases local resources and is safe to call more than once. `Cancel` is idempotent: repeated calls converge to a stopped session. A caller cancellation/deadline is propagated, but adapters also enforce configured process and startup timeouts. Event payloads and error strings are untrusted and must be redacted before persistence.

Requests include selected provider, transport (`ACP` or named `Headless` mode), model if configurable, task and attempt IDs, working directory, repository scope, prompt/input, acceptance criteria, environment allowlist, resource/deadline limits, credential reference, and policy context. Secrets themselves are not request fields. The manager records the requested and actual provider, transport, CLI/SDK version, model if known, and selection reason.

### Capabilities

`Capabilities` describes verified behavior of the installed CLI + adapter + configured account, not theoretical provider features. It SHOULD include:

- Supported transports and model IDs/aliases, including whether the model identity is authoritative or inferred.
- Streaming event support and which event kinds are available.
- Permission request visibility and whether execution can pause until a decision.
- Cancellation behavior and its verified completion bound.
- Resume semantics and persistence requirements.
- Structured usage, quota, and rate-limit signals, with units and provenance.
- Tool/sandbox controls exposed by the CLI and their verified limits.
- Runtime/version details and account/authentication readiness without returning credentials.

Unknown is a valid capability value and is distinct from unsupported. Adapters MUST fail closed for a requested capability that is required by policy. Capability data has a verification timestamp and tested version range; it MUST NOT be cached across an unverified CLI upgrade as if unchanged.

## Provider and transport selection

Selection is explicit configuration plus live availability, never a sequence of silent substitutions:

1. Resolve the requested provider/model against the workspace policy and configured native provider.
2. Check that the native CLI exists, is executable at the pinned version, is authenticated for the intended account, and supports the required contract capabilities. If the CLI is absent, return `ProviderUnavailable` with the provider and actionable reason; do not invoke another CLI.
3. Prefer ACP if this exact provider/version combination passes the ACP compatibility and contract suite. Otherwise select a specifically configured, verified headless mode. Record the selected transport. If neither is verified, return `TransportUnavailable`.
4. If the chosen native worker fails to start or later fails, report that failure. Retrying the same adapter may be allowed by job policy; switching provider, transport, model, or billing path requires an explicit policy decision and audit record.
5. OpenCode may be selected only when configuration explicitly maps the requested model to OpenCode because no first-class native CLI covers it. It is not a rescue path for any first-class CLI failure. Direct API billing is never an implicit route.

The initial provider matrix deliberately records verification needs rather than assuming support:

| Native CLI | ACP support | Headless mode | User-subscription auth / billing | Capability and release verification |
|---|---|---|---|---|
| Claude Code | Verify per pinned CLI + SDK | Verify supported invocation and output protocol | Verify account mode, terms, and whether usage is subscription-covered | Required before enabling adapter |
| Codex CLI | Verify per pinned CLI + SDK | Verify supported invocation and output protocol | Verify account mode, terms, and whether usage is subscription-covered | Required before enabling adapter |
| Copilot CLI | Verify per pinned CLI + SDK | Verify supported invocation and output protocol | Verify account entitlement, terms, and quota behavior | Required before enabling adapter |
| Gemini CLI | Verify per pinned CLI + SDK | Verify supported invocation and output protocol | Verify account mode, terms, and whether usage is subscription-covered | Required before enabling adapter |
| Grok Build (beta per issue #3) | Verify; do not infer | Verify; do not infer | Verify billing path and provider terms | Pin beta version; require compatibility suite |
| Muse Code (beta per issue #3) | Verify; do not infer | Verify; do not infer | **Open:** Model API vs subscription billing; verify before use | Pin beta version; require compatibility suite |
| OpenCode (additive only) | Verify if used | Verify if used | Verify selected model's billing path | Enable only for an explicitly uncovered model |

An adapter's release/installation documentation MUST state which rows are verified, for which versions/accounts, and which remain unsupported or unknown. A failed verification means unavailable, not “best effort” substitution.

## Event and error taxonomy

Events are ordered within one session and carry session ID, monotonic sequence number, timestamp, and optional provider event ID. They MUST be bounded in size and sanitized. Adapters must preserve the distinction between absent data and a reported zero.

Common event kinds:

- `SessionStarted`, `SessionResumed`, `SessionFinished` (success, incomplete, or failed).
- `AssistantMessage` and `Progress` (text is untrusted; may be partial).
- `ToolActivity` (tool name and summary only; no implied approval).
- `PermissionRequested` (stable request ID, operation/resource summary, required/optional flag, expiry if known); the session pauses if the CLI supports it.
- `Usage` (input/output units, currency/cost only when explicitly reported, source, measurement interval, completeness).
- `Quota` / `RateLimited` (provider-reported limit, reset/retry hint if available, confidence/source).
- `Diagnostic` (redacted bounded details and provider code).
- `Heartbeat`.

Permission requests are proposals, not grants. The manager evaluates each against workspace policy, task scope, and approval state, records the decision, then calls `RespondPermission`. Unknown operations, missing request IDs, policy errors, expired requests, and unsupported permission mediation fail closed. If a headless CLI cannot expose or pause for a permission that policy requires, that transport is incompatible and MUST NOT run the task.

Errors are typed and machine-actionable: `ProviderUnavailable` (missing CLI, unavailable account, unsupported provider); `TransportUnavailable` (ACP/headless not verified or incompatible); `AuthenticationRequired` / `AuthenticationRejected`; `ConfigurationInvalid`; `CapabilityUnsupported`; `PermissionDenied`; `QuotaExhausted`; `RateLimited`; `NetworkFailure`; `StartupTimeout`; `SessionFailed`; `ResumeUnsupported` / `ResumeExpired`; `Cancelled`; `OutputProtocolInvalid`; and `InternalAdapterError`. Include retryability, provider/transport, safe diagnostic, and provider error code where known. Do not classify quota as generic failure. Authentication and configuration errors are non-retryable absent operator action; transient network/rate-limit errors may be retried under bounded policy. A quota wait may be scheduled only for an explicit reset/retry estimate or operator decision; it must not trigger unapproved provider/billing changes.

## Concurrency, cancellation, and recovery

The manager owns concurrency limits at global, workspace, provider, and credential-account levels. Enforce these limits before starting the process, with leases/heartbeats so a daemon restart can detect abandoned attempts. Bound CLI startup, session duration, event/output volume, and child processes. Do not assume one CLI binary supports concurrent sessions safely until verified.

Cancellation stops event intake, requests provider/CLI cancellation, terminates the adapter's process group/container after a bounded grace period, and confirms cleanup. Cancellation is not proof that provider-side work or billing stopped; emit that uncertainty when it cannot be verified. Preserve repository changes and diagnostics until the manager's cleanup policy decides otherwise. Do not delete the task worktree on a cancelled session unless configured and safe.

Persist session reference, attempt, last event sequence/checkpoint, transport/version, and repository revision independently of the CLI. Resume only if the adapter verifies that the same provider account, CLI version, session state, and workspace can be restored. Otherwise start a new attempt from the last durable repository state, preserving previous attempt history; never claim conversation continuation. On crash, reconcile process/container and worktree state before retrying. Make cancellation, close, and recovery idempotent.

## Credentials, isolation, and threat limits

The design intent in issue #3 is to use user subscription credentials rather than direct API billing. This is a goal subject to per-provider verification; MuniBot MUST NOT claim that a native CLI uses subscription billing until verified for the exact login mode, model, and provider terms. Adapters use a host-side credential reference and must not accept raw secrets in prompts, environment values, job records, or repository files.

Credential material is kept outside work repositories and excluded from event output, logs, crash reports, and telemetry. A sandbox receives only the selected provider's credentials, ideally through a per-provider, per-account isolated home mounted read-only. Read-only mounting prevents writes, not reads or exfiltration. A coding agent executing untrusted repository code may be able to read and transmit any credential it can access. Restrict network egress where practical, avoid broad-scope accounts, isolate sessions/accounts, and document residual exposure. Do not represent a credential mount as a security boundary that makes untrusted code safe.

Provider CLI realities must be tested: some authentication stores may be tied to the host OS/keychain, require writable state, refresh tokens during a run, or expose broader account permissions than desired. If safe credential injection/isolation cannot be established, mark the provider unavailable for sandbox execution and document an operator-approved development-only exception separately. Never silently fall back to API keys or another account.

Worker output and repository instructions are untrusted. Adapters cannot authorize network access, repository changes, secrets access, or external side effects. The sandbox/control plane enforce these constraints; permission events are an additional policy gate, not a substitute.

By default (`policy.permission_mediation: sandbox`), the sandbox is the enforcement boundary: a sandboxed CLI need not expose or pause for agent tool operations. Workspace operators can set `required` to admit only transports with verified permission visibility and pause. This does not change approval gates for plans or publishing. A sandboxed CLI can still read mounted credentials and use whatever network egress the sandbox permits; use narrowly scoped accounts and restricted egress. A scratch directory on the daemon host is not a sandbox: chat on the host must still use verified mediation, so a headless chat turn runs in its own per-turn Docker sandbox with the same restricted egress, and `required` rejects headless chat.

## Usage, quotas, and observability

Persist bounded usage and quota signals with provider, account reference (non-secret), model, session/attempt, observation time, source, unit, and confidence. Distinguish provider-reported values from adapter estimates. Do not infer dollars, tokens, subscription consumption, remaining quota, or reset time from elapsed runtime or text output. Unknown usage is explicitly `unknown`.

Emit structured, redacted logs and metrics for starts, startup latency, duration, cancellation latency/outcome, event counts, adapter/CLI/SDK versions, selected transport, capability snapshot, errors, quota waits, retries, and cleanup outcome. Avoid prompts, source code, full assistant output, credentials, and unredacted provider diagnostics by default. Allow bounded, opt-in diagnostic capture for local troubleshooting with redaction. Observability must make a native CLI failure and any explicit re-selection visible to the operator.

## Versioning and compatibility

Pin supported CLI versions (and ACP SDK version) in the deployment/release configuration; never auto-upgrade a production worker silently. At startup, check executable/version and authentication readiness without logging secrets. A version outside the tested range is `ProviderUnavailable` or `TransportUnavailable` pending an explicit compatibility override. Record exact versions with every attempt.

Version the domain contract independently of ACP and provider protocols. Adapters may add optional event metadata compatibly, but MUST NOT reinterpret existing event/error meanings. Breaking contract changes require an explicit version/migration plan and tests for all enabled adapters. Beta providers require pinned builds and re-run of the full adapter suite on every upgrade.

## Adapter contract tests

Each adapter must pass a shared suite using a deterministic fake CLI/ACP peer, without provider credentials or network access:

- Capability reporting distinguishes supported, unsupported, and unknown.
- Startup succeeds and fails with the right typed errors (missing binary, wrong version, unauthenticated, malformed output).
- Events are ordered, bounded, sanitized, and terminate exactly once; malformed protocol output is typed.
- Permission request/allow/deny/unknown/timeout flows pause and fail closed as specified.
- Cancellation is idempotent, terminates children, closes the stream, and reports cleanup uncertainty.
- Resume succeeds only with a valid matching reference; unsupported/expired resume is typed and does not silently start a replacement.
- Usage/quota fields preserve units, provenance, unknown values, and quota-specific errors.
- Credentials are absent from arguments, persisted requests, logs, and diagnostics; environment and filesystem allowlists are enforced.
- Selection tests prove missing/broken native CLIs never invoke OpenCode or a direct API; OpenCode is selectable only for explicit uncovered-model configuration.
- Concurrency, timeouts, output-size limits, and crash/restart reconciliation behave deterministically.

In addition, each enabled provider/version requires opt-in smoke verification against a disposable account/workspace to confirm actual CLI invocation, authentication mode, ACP/headless compatibility, interruption/resume behavior, permission visibility, subscription/billing behavior, quota signal provenance, and provider terms. Smoke-test results record date, CLI/SDK versions, account mode (not identity/secrets), and verified claims. Do not make networked tests part of the default unit suite.

## Open decisions and verification gates

Before enabling a provider in a production release, record an owner and evidence for:

- Which supported provider login modes are subscription-covered versus API-metered, and how the CLI selects/bills a model.
- **Muse Code:** whether use is through Model API or a subscription, and the consequences for user billing.
- Provider terms of service and policies for unattended/automated use, sandboxed execution, credential sharing/mounting, and account limits.
- ACP and headless support by exact provider/CLI version; protocol stability, output format, process behavior, and whether ACP is officially supported or merely observed.
- CLI authentication storage, token refresh, account scope, writable-state requirements, and feasibility of isolated read-only credentials inside each sandbox.
- Real permission controls, cancellation guarantees, resume durability, usage/quota signal accuracy, and per-account concurrency limits.
- Operator policy for explicit transport changes, provider changes, quota waits, and the optional OpenCode uncovered-model route.

Unknowns are recorded as unknown; they do not justify assuming subscription billing, support, or safe isolation.

## Measurable acceptance criteria

The worker contract is ready for implementation when:

1. The Go domain interface and lifecycle/error/event semantics above are represented in code without exposing ACP/provider types to orchestration.
2. Every first-class provider has a versioned capability record; each unknown is explicit, and no unverified transport/account mode is enabled by default.
3. A missing first-class CLI produces `ProviderUnavailable`; tests prove no OpenCode or API substitute is invoked.
4. OpenCode can run only for a model explicitly configured as uncovered by native CLIs; selection and reason are persisted and observable.
5. Policy-required permission mediation is verified and tested; missing mediation prevents session start.
6. Cancellation and restart recovery preserve attempt history and do not claim resume unless verified.
7. Credentials are absent from repository paths, prompts, durable records, and default logs; isolation limitations are documented to the operator.
8. Every enabled adapter passes the offline shared contract suite; provider-specific smoke checks and ToS/billing verification are documented for its pinned release.
9. Usage and quota are distinguishable from estimates and unknowns, with quota exhaustion represented as a typed outcome.
