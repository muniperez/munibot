# OpenCode provider adapter

The optional `opencode` provider uses OpenCode's ACP stdio mode. It is an
additive route only for models the operator explicitly declares uncovered by
the first-class native providers. It is never a fallback for a missing,
unauthenticated, failing, rate-limited, or quota-exhausted native worker.

The application composer must explicitly create and register the adapter:

```go
worker, err := opencode.New(opencode.Config{
    Executable:    "/absolute/path/to/opencode",
    CredentialRef: configuredOpenCodeAccount,
    Models:        []string{"provider/model"},
    Verification:  verifiedOpenCodeRelease,
})
```

`New` does not register the worker. The registry routes to OpenCode only when
the selected model is explicitly marked uncovered and no provider was
explicitly selected. `Models` is a strict allowlist in OpenCode's
`provider/model` format; ACP selects the requested model with the `model`
session config option and the adapter fails if OpenCode does not confirm it.

The adapter probes `opencode --version` and `opencode auth list --format json`
before capability reporting and every session. It fails closed unless the
version is in the caller-supplied verification record and every configured
model's provider appears in the auth-list result. The process gets only the
environment variable names in `EnvAllowlist` (default: `HOME`); never pass
secret values as arguments. `CredentialRef` is an opaque operator-configured
profile reference. OpenCode's documented auth list does not establish a
specific user identity or billing mode, so operators must bind that reference
to an isolated OpenCode configuration and verify account selection separately.

## Verification

**Status: not live-verified; unavailable for registry selection by default.**
The adapter does not invent a tested release. Supply an exact
`acp.Verification` record only after the pinned OpenCode CLI passes the
`MUNIBOT_SMOKE=1` test and the provider compatibility checks. Without this
record the generic registry rejects the transport. Unit tests use fake process
launchers and an in-process ACP peer; they never invoke OpenCode or access a
provider account.

Official documentation establishes the ACP command (`opencode acp`), its
stdio protocol, authentication setup, advertised resume/cancel behavior,
model selection through ACP session config, and the auth-list CLI command:

- [OpenCode ACP](https://opencode.ai/docs/cli/acp/)
- [OpenCode CLI commands](https://opencode.ai/docs/cli/commands/)
- [OpenCode configuration and model IDs](https://opencode.ai/docs/config/)

Still unverified for a pinned release/account: the exact `auth list --format
json` schema consumed by the probe, version output shape, account identity
binding, usage/quota reporting, interruption and resume guarantees in MuniBot,
provider terms, and whether a selected model uses subscription or API billing.
The adapter intentionally reports usage and quota as unknown.

OpenCode reads project configuration from the selected working directory and
uses the provider credentials available to its process. Running it against
untrusted repository content therefore retains the worker-spec credential
exposure risk; an isolated CLI home/account and sandbox are required and do
not make readable credentials safe from exfiltration.
