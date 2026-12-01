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
    HomeDir:       "/var/lib/munibot/providers/opencode/account-1/home",
    XDGDataHome:   "/var/lib/munibot/providers/opencode/account-1/data",
    XDGConfigHome: "/var/lib/munibot/providers/opencode/account-1/config",
    EnvAllowlist:  []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME"},
    Verification:  verifiedOpenCodeRelease,
})
```

`New` does not register the worker. The registry routes to OpenCode only when
the selected model is explicitly marked uncovered and no provider was
explicitly selected. `Models` is a strict allowlist in OpenCode's
`provider/model` format; ACP selects the requested model with the `model`
session config option and the adapter fails if OpenCode does not confirm it.

The adapter probes `opencode --version` and the plain-text
`opencode auth list` command before capability reporting and every session.
It fails closed unless the version is in the caller-supplied verification
record and every configured model's provider appears in a recognized
credential or environment row. The text parser accepts only known credential
types or uppercase environment-variable names. The process gets only the
environment variable names in `EnvAllowlist`; there is no default. The
allowlist must include `HOME`, `XDG_DATA_HOME`, and `XDG_CONFIG_HOME`, and the
three configured absolute paths must match the daemon environment and be
distinct. Configure these to per-account directories before starting MuniBot.
Never pass secret values as arguments. `CredentialRef` is an opaque
operator-configured profile reference. The auth-list output establishes
provider credential presence, not a specific user identity or billing mode;
operators must bind the reference to an isolated OpenCode configuration and
verify account selection separately.

## Verification

**Status: not live-verified; unavailable for registry selection by default.**
The adapter does not invent a tested release. Supply an exact
`acp.Verification` record only after the pinned OpenCode CLI passes the
`MUNIBOT_SMOKE=1` test and the provider compatibility checks. Without this
record the generic registry rejects the transport. Unit tests use fake process
launchers and an in-process ACP peer; they never invoke OpenCode or access a
provider account.

Official documentation establishes the ACP command (`opencode acp`), its
stdio protocol, authentication setup, advertised resume/cancel behavior, and
model selection through ACP session config. The reviewed 1.18.29 provider
command implementation documents and implements the plain-text `auth list`
rows parsed here:

- [OpenCode ACP](https://opencode.ai/docs/cli/acp/)
- [OpenCode CLI commands](https://opencode.ai/docs/cli/commands/)
- [OpenCode provider auth docs](https://opencode.ai/docs/cli/providers/)
- [OpenCode configuration and model IDs](https://opencode.ai/docs/config/)
- [OpenCode 1.18.29 provider-list implementation](https://github.com/anomalyco/opencode/blob/v1.18.29/packages/opencode/src/cli/cmd/providers.ts)

Still unverified for a pinned release/account: version output shape, account
identity binding, usage/quota reporting, interruption and resume guarantees in
MuniBot, provider terms, and whether a selected model uses subscription or API
billing. The adapter intentionally reports usage and quota as unknown.

OpenCode reads project configuration from the selected working directory and
uses the provider credentials available to its process. Running it against
untrusted repository content therefore retains the worker-spec credential
exposure risk; an isolated CLI home/account and sandbox are required and do
not make readable credentials safe from exfiltration.
