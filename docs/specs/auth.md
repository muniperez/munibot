# Identity, principals, and roles

**Status:** Design specification for v1
**Tracking:** [#2](https://github.com/muniperez/munibot/issues/2)
**Architecture:** [#1](../architecture.md)
**Related:** [#4 seed flow and tailnet access](https://github.com/muniperez/munibot/issues/4)

## Purpose and scope

Define how the control plane identifies people, links their channel identities,
and decides whether they may act on workspace data. V1 operates one
operator-managed instance for one user. Its persisted identity and ownership
model must support additional users and workspaces without changing what
`owner_id` or `workspace_id` mean, or reinterpreting existing records.

The web console, Discord gateway, and GitHub intake are adapters to the same
control plane. Each supplies a verified external identity; the control plane
resolves it and applies the same workspace authorization rules. Network
reachability and provider credentials do not grant application permissions.

### In scope

- An `Authenticator` port and replaceable identity-provider adapters.
- Mapping stable provider identities to MuniBot principals and internal users.
- Workspaces, memberships, and `owner`, `operator`, and `viewer` roles.
- Authorization for console, Discord, GitHub intake, and control-plane actions.
- Ownership fields, denial behavior, audit events, privacy, and migration rules.

### Out of scope

- OIDC implementation (a future `Authenticator` adapter).
- Public signup, hosted multi-tenant service, billing, or cross-instance identity.
- Final policy for which GitHub issues are eligible for automatic intake, or
  when plans and external side effects require human approval; see
  [Orchestration](orchestration.md).
- Authentication of the MuniBot service to Discord or GitHub. Those integrations
  authenticate the service and do not, by themselves, authenticate a human.

## Terminology

- **External identity:** A stable, provider-issued subject, namespaced by its
  provider. A login name, email, display name, or handle is not a subject.
- **Principal:** A MuniBot record linking one external identity to one internal
  user. A user can have multiple principals, for example Tailscale, Discord,
  and GitHub.
- **User:** The internal person record used as the authorization actor and
  ownership reference. It has no provider-specific login key.
- **Workspace:** An authorization and data-isolation boundary. V1 seeds one;
  the model permits more.
- **Membership:** A user's role in one workspace. Possessing a principal or
  being a member of another workspace does not imply membership here.
- **Owner:** The internal user that owns a business record. `owner_id` is not
  the last editor or the actor who happened to trigger an operation.
- **Actor:** The resolved user on whose behalf a request is made. Automated
  actions retain the initiating actor and are separately attributed to the
  service/integration.

## Committed choices

1. V1 console authentication uses Tailscale `tsnet` `WhoIs`. Define an
   `Authenticator` interface so OIDC can be added without changing domain
   authorization.
2. Resolve a Tailscale identity by its stable provider user ID, not its login
   name. Login names and other profile fields are mutable display data only.
3. Store external identities as principals linked to internal users. Discord
   and GitHub identities, when linked, resolve to the same user rather than
   creating channel-specific users.
4. An identity without a principal, an inactive principal, or a user without
   workspace membership is denied by default. Never create an account or grant
   access from a login name, email match, channel display name, or Tailscale ACL.
5. Tailscale ACLs govern network reachability only. Every application action
   must pass MuniBot authentication and workspace authorization.
6. Create a workspace and owner membership during seed. The seed flow creates
   the owner principal from the seeding operator's Tailscale identity as
   specified by [#4](https://github.com/muniperez/munibot/issues/4); do not
   expose an unauthenticated first-user or public signup path.
7. Workspace-scoped business records carry both `workspace_id` and `owner_id`
   from their first migration. Ownership and authorization are enforced in the
   control plane, not by adapters or worker prompts.
8. Unknown actions, unresolved identities, cross-workspace references, and
   unavailable authorization data fail closed.

## Authenticator contract

Each source adapter uses an `Authenticator` to validate its request and return
an `ExternalIdentity` containing the provider namespace, stable subject, and
optional display-only profile fields. The result must not contain a MuniBot
role or workspace grant; principal resolution and authorization happen after
authentication in the control plane. An absent/invalid identity is an
authentication failure, and provider or verification errors must never be
converted into an anonymous or privileged identity.

The v1 console adapter obtains the Tailscale user identity with `tsnet`
`WhoIs`. Discord gateway events and GitHub App deliveries use their respective
verified stable user IDs through the same contract. A future OIDC adapter
validates issuer/audience/signature and uses (`issuer`, `sub`) as its
provider/subject pair; it does not change principal, user, membership, or role
semantics.

## Logical schema

Use opaque internal IDs (UUIDs are suitable) for primary and foreign keys.
Provider subject values are opaque, case-sensitive strings scoped by provider;
do not parse them as usernames or rely on their display formatting. The schema
below is logical rather than prescriptive SQL.

| Entity | Fields and constraints |
|---|---|
| `users` | `id` primary key; `created_at`; `disabled_at` nullable. No unique key on a login name or email. |
| `principals` | `id` primary key; `user_id` FK to `users`; `provider` and `external_subject` required; optional `display_name`, `login_name`, and `profile_updated_at`; `created_at`, `disabled_at` nullable. Unique (`provider`, `external_subject`). Index `user_id`. |
| `workspaces` | `id` primary key; `name`; `created_at`; `created_by_user_id` FK. A workspace is its own scope, so its primary key is its `workspace_id`; it does not duplicate that value in a `workspace_id` column. |
| `memberships` | `workspace_id` FK; `user_id` FK; `role` enum (`owner`, `operator`, `viewer`); `created_at`, `created_by_user_id`; optional `revoked_at`. Unique (`workspace_id`, `user_id`); index (`user_id`, `workspace_id`). A revoked membership is not an authorization grant. |
| Workspace-owned business records | Required `id`, `workspace_id` FK, and `owner_id` FK to `users`; `created_by_user_id` and timestamps where applicable. Index and constrain queries by `workspace_id`; never infer the workspace from a client-supplied record ID. |
| Security audit events | `id`, `workspace_id` when applicable, `actor_user_id` nullable for unauthenticated denials, action, target type/ID, decision, reason code, timestamp, and minimal source metadata. Append-only to application roles. |

`provider` identifies an issuer namespace, not merely a protocol (for example
`tailscale`, `discord`, `github`, or a future OIDC issuer). `external_subject`
contains that issuer's stable user identifier. For OIDC, include the issuer in
the provider namespace and use the issuer's `sub`, not email.

Principals are many-to-one with users: one user may link multiple providers,
but a provider subject belongs to exactly one user. Enforce that rule with the
unique constraint, including when a principal is disabled; reclaiming or
reassigning a subject requires an explicit audited operation. Display fields
may be refreshed and changed without changing the user or principal key.

Memberships are unique per user/workspace. Role values must be constrained to
the three defined roles. Application logic and transactional membership
changes must preserve at least one active owner in every usable workspace;
do not rely on an unenforced application convention or permit removing the
last owner. The workspace root and identity-directory rows are not
workspace-owned business records and therefore do not carry the business
record pair `workspace_id`/`owner_id`. Memberships are authorization
associations; their `workspace_id` and `user_id` identify their scope and
subject.

### Identity linking

Linking is an explicit, verified operation. It must not merge users because
two providers report the same email, login, or display name. An authenticated
owner may authorize linking a principal to an existing user only after control
of that external identity has been verified by the corresponding adapter. The
link, unlink, or reassignment is audited. Never accept a raw provider subject
from a chat message or repository content as proof of control.

The exact user experience for proving a Discord or GitHub identity and the
recovery path for a lost owner identity remain open (below); until a verified
linking flow exists, an unmatched channel identity is denied rather than
silently creating or attaching a user.

## Role and action matrix

Authorization is the intersection of an active principal, active user,
active membership in the selected workspace, and the role's action grants.
Roles grant only the actions below; they do not grant access to another
workspace or permission to read secrets. An action not listed is denied.

| Action | Owner | Operator | Viewer |
|---|---:|---:|---:|
| Read workspace records, job status, and non-secret results | Allow | Allow | Allow |
| Use manager chat and read own conversation history | Allow | Allow | Deny |
| Create a request or job; inspect, cancel, or retry a job | Allow | Allow | Deny |
| Approve or reject a plan or requested side effect | Allow* | Allow* | Deny |
| Publish a result or perform an authorized GitHub write | Allow* | Allow* | Deny |
| Change workspace policy, projects, or integration configuration | Allow | Deny | Deny |
| Add, revoke, or change workspace memberships and roles | Allow | Deny | Deny |
| Transfer workspace ownership or remove an owner when another remains active | Allow, with safeguards | Deny | Deny |
| Read credentials, provider tokens, or secret values | Deny | Deny | Deny |

`*` A role permits the decision/action only when the configured job and
integration policy calls for it and the resource is in scope. This matrix does
not decide whether a plan, draft PR, merge, or other side effect needs approval.
That policy must be explicit and auditable; the worker cannot grant itself
permission. Secret material is accessed only through narrowly scoped service
adapters when needed, never returned as a workspace record.

`owner_id` does not replace membership authorization. A member can access an
in-scope record according to their role even when another user owns it; a
non-member cannot access it merely by knowing its ID. Ownership is used for
stable attribution and future per-owner policy, not as a shortcut around
workspace isolation. The general workspace read grant does not include
manager chat transcripts: a caller must have the manager chat grant and own
the conversation in that workspace.

## Request authorization flow

1. **Authenticate the source.** The adapter verifies its transport/source and
   extracts a provider and stable external subject. Console identity comes
   from Tailscale `WhoIs`; Discord identity comes from the authenticated
   gateway event's stable user ID; GitHub webhooks must pass configured
   GitHub App delivery verification and provide the event actor's stable user
   ID. GitHub API credentials authenticate MuniBot as an integration, not as
   the human actor.
2. **Resolve the principal.** Look up the exact (`provider`,
   `external_subject`) pair. Ignore profile names as identity keys. Require an
   enabled principal and enabled internal user.
3. **Select scope from trusted context.** The server derives the workspace
   from the authenticated console session, configured channel/project
   binding, or trusted integration configuration. A client, Discord message,
   GitHub issue body, or worker cannot choose an arbitrary `workspace_id`.
4. **Authorize centrally.** The control plane checks an active membership and
   action grant for the resolved user and workspace. Check the same rule for
   reads, mutations, approvals, retries, and external side effects. Filter
   reads by workspace in the query, not only after loading a record.
5. **Persist actor and decision.** Store the initiating `user_id`, workspace,
   source reference, and authorization decision with the request/audit event.
   For asynchronous work, carry this immutable actor context forward and
   re-check membership and action policy before approvals and external writes;
   never treat a queued job or worker as a new human authorization.
6. **Execute through the control plane.** All three adapters call the same
   domain services. Adapters must not create parallel role logic or bypass
   authorization. Tailscale reachability, a Discord bot token, or a GitHub App
   installation token is not a MuniBot role grant.

### Channel-specific behavior

- **Console:** `tsnet` `WhoIs` supplies the Tailscale user identity; the
  principal resolver and membership checks still run for each request. Do not
  trust an unverified identity header from a reverse proxy. Loss of Tailscale
  identity or a missing mapping denies the request.
- **Discord:** Use the gateway event's stable Discord user ID, not username,
  nickname, or message text. Resolve it to the same internal user as any linked
  Tailscale or GitHub principal. An unmapped user cannot create jobs or issue
  approvals. Bot/service-authenticated messages are not evidence of human
  identity.
- **GitHub:** Verify the delivery using the configured GitHub App integration,
  then identify the human event actor from the stable GitHub user ID. Resolve
  and authorize that actor before treating an event as a user request or
  approval. Issue text, commit authorship strings, and GitHub installation
  identity alone do not authenticate a requester. For polling, the verified
  App integration reads the issue timeline; only a mapped, authorized actor on
  the `munibot` label addition can trigger
  [automatic intake](orchestration.md#github-intake).
  GitHub writes by MuniBot are attributed to the initiating internal user in
  MuniBot audit records and to the service identity at GitHub.

## Failure behavior

- Missing, malformed, expired, or unverifiable source identity: reject; do not
  continue as an anonymous or service user.
- No matching principal, disabled principal/user, or no active membership:
  deny with a generic user-facing response; record a reason code without
  disclosing whether another account exists.
- Unknown role, action, workspace, target, or policy: deny. Do not fall back
  to owner, operator, the first user, a channel administrator, or a Tailscale
  ACL.
- Identity-provider or membership-store outage: fail closed for protected
  operations. Do not rely on stale positive role data past its defined cache
  validity; cache duration and revocation guarantees must be selected before
  implementation.
- Cross-workspace or mismatched `owner_id`/`workspace_id` references: reject
  and emit a security audit event. Do not reveal whether the target exists
  outside the caller's workspace.
- Failed or uncertain membership changes, identity links, and externally
  visible actions must not be reported as successful. Use transactions and
  idempotency/reconciliation where required by the architecture.

Denials must not leak user lists, provider subjects, workspace existence,
secrets, or internal authorization rules to an unauthenticated caller.

## Audit and privacy

Audit identity-link changes, membership/role changes, ownership transfers,
authorization denials for sensitive actions, approvals/rejections, and
security-sensitive GitHub side effects. Record actor user ID (when resolved),
workspace, action, target, decision/reason code, timestamp, and source/event
reference. Never log access tokens, secret values, full authentication
assertions, or unnecessary profile data. Use bounded retention for source
payloads and redact provider output as described in the architecture.

Persist only the provider subject and profile fields needed for identity
resolution and display. Treat names, email, avatars, and channel metadata as
optional, mutable, personal data; do not use them in authorization or emit
them in routine logs. Define retention/deletion behavior for disabled users
and audit records before implementation; removing a user must not erase the
audit trail or orphan owned records.

## Migration and multi-user invariant

- Create the initial workspace, owner user, Tailscale principal, and owner
  membership during the reviewed, resumable seed process in [#4](https://github.com/muniperez/munibot/issues/4).
- Migrate all workspace-owned tables with non-null `workspace_id` and
  `owner_id` foreign keys before writes are enabled. Backfill existing rows
  from the seed owner and initial workspace; reject deployment if any owned
  row remains unscoped. Do not infer identity from mutable logins during a
  backfill.
- Every repository query and mutation for a business record is constrained by
  `workspace_id`; every operation is authorized against an active membership.
  Add indexes and foreign keys to make isolation enforceable and testable.
- Adding a user adds a user and verified principal, then an explicit
  workspace membership. It does not change the meaning of existing IDs,
  ownership, or data. Adding a workspace requires explicit membership and
  resource assignment; membership in one workspace grants nothing in another.
- Ownership transfer is an explicit, audited domain operation, never an
  implicit consequence of login changes, account linking, or membership role
  changes. Preserve `owner_id` and `workspace_id` through retries, worker
  execution, and integration delivery.

## Open decisions

Items 1–2 are resolved in the orchestration spec. Resolve the remaining
policies in the relevant implementation/spec review before enabling the
corresponding behavior:

1. **GitHub intake authorization (resolved):** A mapped, authorized human
   adding the `munibot` label is the requester; see
   [GitHub intake](orchestration.md#github-intake).
2. **Approval policy (resolved):** Jobs default to no approval gates and
   publish draft PRs automatically. Plan and publication gates are
   configurable; cancellation is separately authorized and MuniBot never
   merges. See [Lifecycle and gates](orchestration.md#lifecycle-and-gates).
3. **Identity-link proof and owner recovery:** What channel-specific challenge
   verifies Discord/GitHub account control, and how is access recovered if the
   only owner Tailscale identity is lost? Do not use email matching or a
   support backdoor as an implicit answer.
4. **Workspace/project binding:** What configuration maps Discord servers,
   GitHub repositories/installations, and console requests to workspaces, and
   who may change those bindings?
5. **Revocation and cache timing:** What is the maximum time for a removed
   principal or membership to lose access, especially for in-flight jobs?
6. **Privacy lifecycle:** What retention period applies to principal profile
   fields, source events, and immutable audit records; how are deletion
   requests handled while preserving referential integrity?

## Testable acceptance criteria

- [ ] Fresh seed creates exactly the configured initial workspace, owner user,
      Tailscale principal, and active owner membership; rerunning/resuming seed
      does not create duplicates or silently change the owner.
- [ ] Two provider subjects with different login names can link to one user;
      changing either login name leaves identity resolution unchanged.
- [ ] Matching email or display name across providers never links principals;
      duplicate (`provider`, `external_subject`) assignments are rejected.
- [ ] Unmatched/disabled principals, disabled users, missing/revoked
      memberships, unknown roles/actions, and unavailable auth state all fail
      closed on console, Discord, GitHub, and control-plane entry paths.
- [ ] A viewer can read permitted workspace records but cannot create jobs,
      approve, mutate configuration, or access secrets. An operator cannot
      change membership or workspace policy. An owner can administer the
      workspace without bypassing explicit approval policy.
- [ ] Every business record is scoped by non-null `workspace_id` and
      `owner_id`; workspace-scoped reads and writes cannot cross boundaries,
      even when a caller supplies another workspace's record ID.
- [ ] Tailscale ACL access without a mapped principal and membership does not
      authorize an application action. Discord/GitHub service credentials do
      not substitute for a mapped human actor.
- [ ] Async work preserves the initiating actor and is re-authorized before
      sensitive actions; removing a membership prevents subsequent protected
      actions according to the selected revocation bound.
- [ ] Identity linking, role changes, denials, approvals, ownership transfers,
      and sensitive external actions produce redacted, attributable audit
      events; logs contain no credentials or full authentication assertions.
- [ ] Adding a second user or workspace requires only new rows/memberships and
      does not change existing `owner_id` or `workspace_id` semantics.
