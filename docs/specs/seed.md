# Seed flow and private access

**Status:** Proposed v1 operational design

**Tracking:** [issue #4](https://github.com/muniperez/munibot/issues/4)

**Related:** [architecture, issue #1](https://github.com/muniperez/munibot/issues/1) · [identity and roles, issue #2](https://github.com/muniperez/munibot/issues/2)

## Purpose and scope

`munibot seed` provisions one operator's MuniBot instance on a VPS and establishes private access for that operator. v1 supports Hetzner first, one self-hosted instance and one owner, with ownership records shaped for future workspace membership rather than hard-coding a mutable login name. This is not a hosted service.

The operator reviews a concrete plan before any provider or host mutation:

```text
munibot seed plan [flags]
munibot seed apply RUN_ID --digest DIGEST
```

Planning is read-only apart from writing a local plan/journal. Applying is explicit, restartable, and must not silently broaden the plan. The intended endpoint is private HTTPS on the operator's tailnet at `https://munibot.<tailnet>.ts.net`, with no required public application port or custom domain. Tailscale SSH is the maintenance path.

This spec defines behavior and operational boundaries, not exact Hetzner or Tailscale API calls. Items requiring product/API verification are called out instead of assuming provider semantics.

## Prerequisites and inputs

The operator must have:

- A supported local `munibot` CLI and a working network connection.
- A Hetzner account/project and the minimum scoped credential needed for the planned operations. The exact credential type, scopes, API limits, and resource capabilities are implementation-time verification items.
- A Tailscale tailnet and an authenticated operator identity in it. The operator must be able to authorize the daemon's `tsnet` node identity and use the proposed private access path. The exact authentication/bootstrap mechanism is an open verification item; do not assume an auth-key format, lifetime, reusable/ephemeral semantics, or certificate behavior.
- A local, private state directory with sufficient space for a durable seed journal. The CLI must explain its location and permissions before applying.
- Explicit values for provider project/region, instance name, server type, image, SSH/maintenance choice, daemon release, and persistent storage/backup choice. Defaults, if offered, are visible in the plan and never imply consent.

The plan command collects missing non-secret choices interactively or via flags, validates their shape, and records the resolved values. Secret values are entered through a protected prompt or an approved secret source; they must not be accepted as ordinary command-line arguments. A plan must identify whether it has verified access to the relevant provider and tailnet, and report checks it could not perform. Planning must not create cloud resources, alter firewall rules, issue credentials, join a node, or enroll an owner.

The operator can cancel a plan without side effects. An incomplete prerequisite is a clear blocker, not an invitation to guess.

## Plan, digest, and approval

`seed plan` produces a human-readable, machine-readable plan, and a durable journal entry. The plan includes:

- Plan schema/version, creation time, instance identifier, and selected provider/project/region.
- Desired and observed state for each resource; actions to create, reuse, update, or leave unchanged.
- Server sizing/image, disk and persistence strategy, software/release version, and any network policy/firewall changes.
- Daemon identity and intended private hostname/access mode, including whether the target is Tailscale or an explicitly selected alternative.
- Owner enrollment method and the user identity to be bound, or a clear pending-enrollment warning if it cannot yet be verified.
- Required secrets by purpose and source/reference, never secret contents; expected data-loss or replacement risks.
- Prerequisite results, warnings, unresolved assumptions, estimated provider costs when available, and actions that cannot be verified before apply.
- Ordered stages, checkpoints, and compensation/recovery notes.

The CLI displays a digest with the complete plan. The digest is a collision-resistant hash (proposed SHA-256) of a versioned canonical serialization of all effect-bearing plan fields. Canonicalization rules, serialization format, and digest encoding must be fixed and tested before implementation. Ordering and formatting changes that do not alter effects should not change the digest; any change to an effect-bearing input, target, resource, identity, network exposure, secret reference, software version, or action must change it. Secret material is excluded; a non-secret stable reference or keyed fingerprint may bind which credential source is intended without revealing the credential.

`seed apply RUN_ID --digest DIGEST` proceeds only when the digest exactly matches the current approved plan in the local journal. It must reject a missing plan, mismatch, malformed digest, unsupported plan version, or a stale plan whose important preconditions have changed. On mismatch/staleness, show the changed fields and require the operator to plan and approve again. Approval binds to this plan and instance, not to an arbitrary later plan; it is recorded with timestamp and the local actor context available. Approval itself is an explicit CLI action, not inferred from having run `plan`.

The CLI must disclose that local digest approval is not cryptographic proof of a human's identity and does not protect a compromised operator workstation. Never print secrets as part of a plan to make the digest reproducible.

## State machine and journal

Each seed run has a stable run ID and a durable, append-only event history. The local journal is the source of truth for orchestration and records desired state, plan digest, stage transitions, provider resource identifiers, redacted outcomes, retries, and checkpoints. Store it with restrictive filesystem permissions; use atomic replacement/fsync for checkpoint writes where supported. Do not store provider or Tailscale credentials in the journal. Whether the journal also needs a remote encrypted backup is unresolved.

Proposed lifecycle:

```text
draft → planned → approved → provisioning → configuring → joining_tailnet
      → enrolling_owner → verifying → complete

Any active state → blocked | failed_recoverable | failed_terminal
blocked/failed_recoverable → provisioning/configuring/joining_tailnet/... (resume)
planned/approved → cancelled
```

Each stage records `started`, `succeeded`, `failed`, or `needs_operator`, its inputs/outputs (redacted), and a checkpoint. Only a completed stage is skipped on resume after reconciliation confirms its postcondition still holds. An uncertain result is reconciled before retry: never assume an API timeout means a create/update did not happen. Retries are bounded/backoff-controlled for transient failures; validation, authorization, and incompatible-state failures stop for operator action.

Resume is explicit and scoped to the same run, for example `munibot seed resume RUN_ID --digest DIGEST`. Resume verifies the approved digest, re-reads provider and host state, and continues from the first unsatisfied postcondition. If re-planning changes the desired effects, create a new plan/run and require new approval; do not mutate an approved plan in place.

The journal must permit safe recovery after local process interruption, host reboot, network loss, and uncertain provider responses. It must identify orphaned resources created by this run, but may not delete resources it cannot confidently attribute to the run.

## Provisioning boundaries and stages

Provider operations are behind a Hetzner adapter; seed orchestration and state transitions must not depend on provider-specific API details. The adapter exposes inspect, create/update, wait/reconcile, and delete/compensate operations with stable external resource references and typed failures. It must not pretend that all provider operations are transactionally atomic.

1. **Preflight:** verify CLI version, journal permissions, required local tools/configuration, account/project access, and all resolvable selections. Show read-only checks and blockers. The pinned release must be installable before any billable provider mutation (stage `bootstrap.release`):
   - **Published release (default):** plan, apply before approval, and resume before any provisioning Apply (including drift repair of a stage that had succeeded) fetch the pinned `deploy/install.sh` and `checksums.txt`, compare them with the approved digests, and probe the linux archive for the selected server type's architecture (setting `server_arch`, derived from the server type) listed by exactly one two-field entry under the same rule the host verifier uses with a ranged GET (redirects allowed, no credentials). A missing, unreachable, or mismatched asset is a blocking check that names the release, asset, URL, and remedy, and never a redirect target or raw transport error, so apply and resume make no provider calls. A failing blocking check is reported before the digest comparison, so it is not mistaken for a stale plan. The installer must support offline installs (`MUNIBOT_RELEASE_DIR`), or the check fails. The plan shows the check as `release availability`, passed or failed.
   - **Local artifacts (pre-release validation):** the config names a locally built linux archive in the GoReleaser layout and the `deploy/install.sh` to run. Plan derives the tag from the archive name and records the SHA-256 of the archive, the installer, and a generated one-line `checksums.txt` in the settings, so they are part of the digest; a later change to the files blocks apply as stale. After host readiness, the files are uploaded over the pinned bootstrap SSH channel to `/var/lib/munibot-seed/artifacts/<tag>/`, verified on the host, and installed from there (`MUNIBOT_RELEASE_DIR`) with the same post-install verification and no download. The host architecture must match the archive.
   - In both modes `bootstrap.munibot` fetches (or copies the staged upload of) the installer, `checksums.txt`, and archive once, verifies them against the approved digests, and runs the installer offline from those files with `MUNIBOT_RELEASE_DIR`; the installer never downloads release assets itself. Each run uses a private root-only directory (`mktemp -d`), and uploads and installs on a host hold the `/run/munibot-seed/lock` flock, so concurrent runs can't swap verified files.
2. **Provision:** ensure the selected server and only explicitly planned persistent resources exist. Record provider IDs immediately. Reconcile before creating to prevent duplicates. Do not replace an existing server or destroy attached data as an implicit retry.
3. **Network boundary:** configure only the access required for installation and operation. The default must not expose a public application listener. Public inbound exceptions are itemized in the plan and require explicit approval; no broad “open all” default. Exact Hetzner firewall and outbound rules require verification.
4. **Host bootstrap:** install/configure the supported runtime and MuniBot release using a repeatable, version-pinned process. Establish a secure maintenance path before depending on remote configuration. Do not embed credentials in cloud-init/user-data, process arguments, shell history, image layers, or logs. If a provider bootstrap channel can expose sensitive startup data, document and verify its access controls before using it.
5. **Daemon configuration:** install durable config and service supervision, configure database/storage according to the architecture, and keep secret values in an operator-controlled secret facility or a protected host file. The exact secret backend and database layout are implementation choices.
6. **Tailnet join:** start the daemon's `tsnet` node as the service identity `munibot`, separate from the human owner identity. Join only after the operator has authorized the intended node. Persist any required node state with restrictive permissions so restart does not accidentally create a new identity. Exact `tsnet` auth and state behavior must be verified against supported library/API versions.
7. **Owner enrollment:** bind the seeding user's authenticated Tailscale identity to the initial MuniBot owner principal and workspace membership. Never treat the daemon's `munibot` node identity, a submitted email, or an unverified hostname as proof of the human's identity. Enrollment should use a short-lived, single-use bootstrap flow bound to an independently verified Tailscale identity; revoke/consume it after success. The precise proof and API are unresolved and must be designed with issue #2 before implementation. Until proof succeeds, keep the console uninitialized and deny ordinary application access.
8. **Verify:** check daemon readiness, private reachability, HTTPS certificate/hostname behavior, authorization, owner membership, persistent restart behavior, and absence of unintended public application exposure. A successful provisioning command is not “complete” until these checks pass or an explicitly described operator action remains.

The remote daemon and local seed process must each have clear ownership of their state. The local journal is not a replacement for durable application state on the VPS.

## Private access and maintenance

### Tailscale mode (default)

Run the daemon's private console through `tsnet` as the node `munibot`; serve the console at the intended `https://munibot.<tailnet>.ts.net` URL, reachable only by authorized tailnet members and policy. Do not require a public application port, inbound router configuration, or custom domain. Tailscale reachability is only the outer boundary: the console must still authenticate the request, resolve the human principal, and enforce MuniBot workspace authorization as described in [issue #2](https://github.com/muniperez/munibot/issues/2).

The `ts.net` hostname and HTTPS certificate details are an intended deployment outcome, not assumed API behavior. Before implementation, verify current supported `tsnet` serving/listener and certificate flows, required tailnet settings/permissions, hostname selection, renewal, and failure modes. If the required certificate cannot be obtained, fail closed with an actionable diagnostic; do not silently serve unauthenticated HTTP or expose a public listener.

Maintenance uses Tailscale SSH where available and authorized by the operator's tailnet policy. It is separate from application authentication and does not imply public SSH access. Whether bootstrap requires a temporary provider console/SSH mechanism, which host accounts are created, and how SSH access is disabled after Tailscale SSH readiness are open operational choices. The plan must expose any temporary inbound access and require an explicit cleanup/verification step; prefer provider console or an already authorized private path over a public port.

### Headscale and public-domain alternatives

- **Headscale:** may be supported only as an explicit alternate control server. Do not imply that a Headscale-managed node receives Tailscale's `*.ts.net` hostname or certificates. The operator must supply/operate an alternate private DNS and HTTPS certificate mechanism, or accept a documented non-HTTPS limitation. Exact supported `tsnet`/Headscale compatibility and certificate solution are unresolved. Default deployment remains Tailscale.
- **Public domain + Caddy:** optional, explicitly selected mode for operators who want a public endpoint and own a DNS name. Plan the domain, DNS/certificate prerequisites, Caddy configuration, and exposed ports. Require explicit approval for public reachability and document the added attack surface. This mode is not needed for the default install and must not be enabled as fallback when tailnet setup fails.

## Configuration and secret handling

Keep non-secret configuration versioned and inspectable, with explicit instance/workspace identity, provider resource references, selected access mode, service version, and storage paths. Use restrictive ownership and permissions for private config. Store references to secrets where possible; never commit secrets, include them in plans/digests, log them, or send them to telemetry.

Provider credentials should be supplied only to the local seed process through a protected prompt or supported secret store, with least privilege and a documented revocation path. Tailscale enrollment material must be short-lived/least-privilege if the verified mechanism supports those properties, must be transmitted over an authenticated protected channel, and must not be persisted in plain-text journal or host logs. If the implementation cannot meet these conditions, stop and require manual operator enrollment rather than weakening them.

Host-side tokens/keys are distinct from human identity and from the daemon node's persistent state. Set file permissions, rotation/revocation procedures, and redaction rules for each. The operator must be told which credentials remain on the host and how to rotate them.

## Health, upgrades, and backups

Expose local/private readiness and liveness checks that distinguish process health, persistent store availability, tailnet connectivity, HTTPS serving, and owner enrollment. Provide `munibot seed status` (or equivalent) with stage/run ID, resource references, last successful check, and redacted blockers. Health output must not leak secrets or promise access based solely on a successful TCP check.

Pin installed versions and report the current and target versions before upgrade. Upgrade is a separate reviewed operation: back up durable state, verify compatibility/migrations and available rollback path, then replace the service without changing provider exposure or identity. Preserve `tsnet` node state and data across restart/upgrade. Seed must not silently upgrade an existing installation as a side effect of resume.

Back up database state, durable MuniBot configuration, required non-recreatable daemon identity state, and the seed journal using encrypted operator-controlled storage. Never include secret material in an unencrypted backup. Document restore order, access to backup keys, and a restore verification check before production readiness. Backup cadence, retention, and supported restore target remain configurable/open decisions.

## Failure, rollback, and recovery

Provisioning is a sequence of compensatable operations, not a transaction. Report completed stages and retained resources on every failure. Preserve useful state by default; do not “clean up” a partially initialized VPS if doing so risks deleting data or losing access.

- Before any remote mutation, cancellation leaves provider state unchanged.
- After resource creation, a recoverable failure leaves the resource and journal intact; resume reconciles and continues.
- A terminal configuration failure blocks application access and reports manual repair or explicit destroy options.
- Destructive rollback requires a fresh, explicit plan naming every resource and data-loss consequence. It must not delete pre-existing or unattributed resources.
- If owner enrollment, private TLS, or tailnet verification fails, keep public app access closed. Leave the host recoverable through the planned maintenance channel or require operator/provider-console intervention.
- If a credential is suspected exposed, stop, redact/limit logs, revoke/rotate it using provider-supported procedures, and require a new plan when access or effects change.
- On delete, distinguish provider resource deletion from application data/backup deletion; both need explicit scope and confirmation.

## Explicit network exposure

Default mode:

- No publicly reachable MuniBot console/API or other application port.
- No custom domain or public DNS requirement.
- Private console traffic uses tailnet connectivity and HTTPS.
- Maintenance uses tailnet-based Tailscale SSH, subject to verified setup and policy.
- Outbound connections needed for provider setup, software distribution, application integrations, and tailnet control/data plane must be documented and limited where practical. Exact destinations/protocols require implementation verification.
- Any temporary or permanent inbound exception is called out individually in the plan, has a reason and removal check, and requires explicit approval. If it cannot be removed or verified, mark deployment incomplete.

The public-domain/Caddy alternative changes these guarantees and must be a visibly separate access mode.

## Non-goals

- SaaS or multi-tenant hosting, public signup, billing, or operator account management.
- Automatic creation of tailnet policies or broad ACL changes.
- Guessing Tailscale/Headscale authentication, identity, hostname, certificate, or SSH behavior.
- Automatic public exposure or fallback to HTTP when private HTTPS cannot be established.
- Multi-provider parity in v1; Hetzner is first.
- Destructive “reset” as an implicit recovery operation.

## Unresolved choices and verification tasks

1. Verify the supported Hetzner resources, credential scopes, polling/consistency behavior, firewall capabilities, bootstrap channels, quotas, and cleanup semantics using current official documentation and a disposable test project.
2. Verify supported Go `tsnet` authentication, persistent node state, node naming, private serving, HTTPS certificate issuance/renewal, required tailnet settings/permissions, and outage behavior. Do not encode assumptions as guarantees.
3. Specify how the local seeding user proves their Tailscale identity to the uninitialized daemon. Confirm a supported, auditable, single-use enrollment path with issue #2; distinguish the human principal from service-node identity.
4. Decide journal encryption/backup, locking/concurrent invocation behavior, secret-provider interface, database deployment, host account/bootstrap path, and exact CLI resume/status/destroy syntax.
5. Decide how Headscale users obtain private HTTPS and whether it is supported in v1 or only documented as an alternative.
6. Decide optional public-domain/Caddy scope, DNS automation policy, certificate ownership, exposed port policy, and whether it is supported in v1.
7. Define health probes, upgrade/migration rollback guarantees, backup retention, and restore acceptance before declaring the installer production-ready.

## Observable acceptance scenarios

1. **Plan is non-mutating:** With valid sample provider and tailnet configuration, `munibot seed plan` shows all intended actions, risks, network exposure, unresolved checks, and digest; provider resources and tailnet membership remain unchanged.
2. **Approval is exact:** Applying with no digest, an altered digest, a digest from another instance/run, or a stale plan is rejected before mutation and identifies how to re-plan. The exact displayed digest succeeds only for its approved plan.
3. **Resume is safe:** Interrupt after each provisioning/configuration checkpoint, then resume. Reconciliation avoids duplicate resources and repeats only unsatisfied idempotent actions. An uncertain create response is inspected before retry.
4. **Secrets stay secret:** Inspect plan output, journal, command diagnostics, service logs, and test fixtures; none contain credential values. Secret inputs are not accepted as ordinary flags and are redacted on errors.
5. **Owner identity is verified:** An uninitialized service denies access. A valid one-time enrollment binds the seeding human's authenticated Tailscale identity to the owner principal/workspace; wrong, expired, reused, or service-node identity proof is rejected. Identity proof details depend on the verified mechanism.
6. **Private access works:** On a supported Tailscale tailnet, an authorized device reaches the private HTTPS console at the configured name, while a non-tailnet client cannot. TLS and restart/renewal behavior are verified against supported APIs.
7. **No silent exposure:** Inspect provider firewall and host listeners after default provisioning: there is no public MuniBot application port. A requested public exception appears explicitly in the plan, requires approval, and is verified/removed as specified.
8. **Maintenance path is explicit:** The operator can perform the documented Tailscale SSH maintenance flow after enrollment. Loss of that path produces a clear recovery instruction; the installer does not silently open public SSH.
9. **Failure preserves recoverability:** Simulated provider denial, tailnet failure, and owner-enrollment failure leave a redacted journal and report exact retained resources. Application access stays closed and no destructive cleanup occurs without a separate approved plan.
10. **Headscale and public mode are honest:** Headscale planning does not claim `ts.net` certificates. Selecting public-domain/Caddy mode explicitly lists DNS/TLS requirements and inbound exposure; it is never selected automatically.
11. **Operations are recoverable:** Status distinguishes readiness conditions; upgrade is version-pinned and separately approved; a documented encrypted backup can be restored with daemon configuration and identity intact.
