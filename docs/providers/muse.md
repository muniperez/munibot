# Muse Code worker adapter

The Muse adapter invokes the native `muse` CLI through its documented headless
`muse exec` surface. It is intentionally **unverified and unavailable to
registry selection** until the assumptions below are tested against a pinned
release and disposable account. It does not use ACP.

## What official documentation confirms

Checked 2026-11-30:

- [Muse Code overview](https://dev.meta.ai/docs/muse-code) documents the `muse`
  binary, `muse --version`, interactive browser/API-key sign-in, and a
  separate headless `muse exec` mode.
- [Headless and CI](https://dev.meta.ai/docs/muse-code/extending#headless)
  documents `muse exec`, `--json` JSONL output, `--prompt-file`,
  `--disable-approval` (disables prompts while retaining Muse's sandbox),
  `--session-id` continuation, and `--max-model-steps`. It does not specify the
  JSONL event schema or how a newly started session ID is emitted.
- [Authentication and billing](https://dev.meta.ai/docs/muse-code/auth)
  documents `META_API_KEY` for non-interactive use and says it takes priority
  over stored credentials. It describes token-based pay-as-you-go API billing
  and a monthly subscription, but does not establish which account/billing
  route this adapter would use for a headless run.
- The overview documents a separate versioned protocol exposed by `muse serve`.
  This is not evidence of ACP compatibility; ACP support remains unknown.

## Explicit assumptions; not verified

The following assumptions are isolated in the provider hooks and must be
confirmed before enabling this adapter:

1. `muse auth status --json` exists, is read-only, exits successfully for an
   authenticated account, and returns JSON with `version` and boolean
   `authenticated` fields. The official authentication page does not document
   this command or output. The probe fails closed for errors, malformed output,
   missing fields, and unauthenticated status.
2. `muse exec --json --disable-approval --prompt-file /dev/stdin` is accepted
   on the target POSIX hosts and reads the prompt from stdin. Official docs
   document a prompt-file path, but do not document `/dev/stdin`; the adapter
   keeps prompt and acceptance criteria out of process arguments.
3. JSONL records are compatible with the generic headless parser's assumed
   `session`, `message`, `progress`, `tool`, and `result` record shapes. The
   official docs confirm JSONL, not these record names or fields.
4. A configured `CLIVersion` is an exact operator pin compared to the probe's
   `version` value. It is not a tested compatibility claim.

The adapter does not enable resume. Although Muse documents `--session-id`,
capturing and confirming the native ID from actual output is not verified.
Permission request visibility and pause are reported unsupported because this
headless invocation disables prompts; usage, quota, cancellation bounds, and
other event capabilities remain unknown. The provider-side effect of killing
the local process is not verified.

`Verification.At` and `Verification.TestedRange` are deliberately unset.
`workers.Registry` therefore refuses to select Muse even if its authentication
probe succeeds. Do not populate verification metadata or treat API-key
availability as proof of subscription coverage without a release-specific
smoke test and billing/terms review.

## Configuration and local verification

Create a worker only with an absolute executable path, a pinned version, and a
non-secret credential reference. The probe's environment allowlist defaults to
`META_API_KEY`; a session receives only the environment names explicitly
allowed by its authorized `StartRequest`. The value itself is supplied by the
operator's process/secret mechanism and is never part of worker arguments or
requests. Stored browser credentials and their filesystem/keychain isolation
have not been verified.

The adapter runs its own `muse` sandbox with approvals disabled, but this is
not a substitute for MuniBot's task sandbox or permission policy. Never expose
broad credentials to untrusted repository code. Real-provider tests are not
part of the default suite; verification requires a disposable account, a
pinned CLI release, and explicit review of billing, unattended-use terms,
output/session protocol, cancellation, and credential isolation.

Current assumptions and verification blockers are tracked in [issue #41](https://github.com/muniperez/munibot/issues/41).
