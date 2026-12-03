# Orchestration, intake, and delivery

- **Status:** v1 design specification
- **Tracking:** [#19](https://github.com/muniperez/munibot/issues/19) · [owner decisions #17](https://github.com/muniperez/munibot/issues/17)
- **Contracts:** [architecture](../architecture.md) · [identity and roles](auth.md) · [workers](workers.md)

This spec defines v1 behavior from an authorized request to a validated draft
PR. By default neither the plan nor draft publication needs human approval.
MuniBot never merges a PR. Other channels and trackers are out of scope.

## Shared control-plane contract

Adapters submit actions with a verified source identity, a stable event or
idempotency key, a trusted binding, and an action payload. The core resolves the
binding to a workspace and, for work, a configured project (repository ID,
installation, allowed base ref and checks). It resolves the human and
authorizes the action under [auth](auth.md) before committing business state.
Binding, repository, policy, identity, and permissions cannot be granted by
message text, issue content, or worker output.

| Action | Required payload (in addition to verified context) | Durable result |
|---|---|---|
| Submit work | Authorized project, request text, stable source reference, optional issue context | One request and job per accepted source key; replay returns the same IDs |
| Decide a gate | Job ID, gate kind (`plan` or `publish`), exact gate token, approve/reject | One audited decision against the open gate |
| Request plan revision | Job ID, exact plan gate token, feedback | Superseded gate and new planning cycle |
| Cancel / retry | Job ID and explicit action | Cancellation intent, or a retry from the saved checkpoint; replay does not repeat the action |
| Chat | Conversation scope and user message | One turn per source key and a durable assistant response or failure |
| Read status | Job ID or bound job-thread reference | Current version, stage, safe reason/next step, open gate and result links as authorized |

Optional issue context is an authorized same-project GitHub issue reference
(repository ID, issue ID/number and URL). For GitHub intake it also carries
the verified label-time title/body snapshot below; for Discord or console
work the link is reference-only and does not fetch issue content. No source
includes issue comments or later issue edits in planner input.

Every business record below carries `workspace_id` and `owner_id`. New requests
are owned by their requesting user; job records inherit ownership. Preserve the
initiating user and principal separately from any approver or retry actor.
Automated work is attributed to the original actor plus the service identity.
Reauthorize protected actions against current grants, including the original
actor's authorization for external writes; a queue retry or approval does not
grant otherwise missing permissions. Do not retry definitive denials
automatically. Persist only bounded, redacted request/output and diagnostic
data, never secrets. Audit sensitive decisions with action, actor, target,
source and reason.

PostgreSQL owns state. Every accepted transition commits its versioned event
and any wake-up/notification intent in the same transaction (using an outbox if
needed). River deliveries carry IDs, not payload authority; duplicate or stale
wake-ups must be harmless. Consumers reload current state, use a row lock or
version compare-and-swap, and do not infer state from queue presence. Read and
mutate records in workspace scope. Keep a monotonic job event sequence for
status projections, which must not overwrite newer status on redelivery.

## GitHub intake

Poll with the configured GitHub App installation, immediately on startup and
then every 60 seconds by default (configurable; no overlapping scan for a
binding). Back off on errors and honor GitHub retry/rate-limit hints. Enumerate
all pages of currently `munibot`-labeled issues in bound repositories and
also inspect issues with nonterminal GitHub jobs even when absent from the label
query. Ignore PRs and never admit a closed issue. An incomplete listing or
timeline is not evidence of a removal. Do not infer identity or mutating
events from issue snapshots.

- Use the issue timeline's `labeled` and `unlabeled` events for the exact
  `munibot` label. Use GitHub's timeline order; deduplicate events by stable
  event ID. The latest unmatched addition is the only candidate for intake
  and the current issue must still carry the label. Require a consistent
  timeline and current label snapshot; on missing events, uncertainty or
  conflicting snapshots, retry the read without admitting work. A currently
  labeled issue can be admitted on the first scan; do not replay work for past
  additions that are no longer active.
- The requester is the stable GitHub user ID of the human actor on that
  **`labeled` event**, mapped and authorized to submit work in the bound
  workspace. Issue author, assignee, assigner, App identity and
  edits/assignment alone do not trigger work. Deny missing, unmapped, disabled,
  bot or unauthorized actors; audit a definitive denial once for that event,
  requiring a fresh authorized add to try again. A transient auth outage does
  not consume the event.
- Before admitting the candidate, verify that the poll-time title and body
  are the versions visible at the `labeled` event. Compare the most recent
  title change (`renamed` timeline event) and body last-edit time (for
  example, GitHub GraphQL `Issue.lastEditedAt`) with the label event's
  timestamp and ordering. Use an authoritative no-edit result for an
  unchanged field; general `updated_at` is not a content-edit timestamp.
  Require a consistent content, edit-metadata and active-label read; recheck
  on concurrent changes or temporary read failures. Read title and body with
  their edit evidence, then confirm the same active label epoch and content
  revision before saving the snapshot. Reject and audit the
  epoch if either field was edited after labeling, including edits by the
  labeler: v1 does not reconstruct earlier content. Require remove/re-add by
  an authorized actor to accept the changed text. If metadata is unavailable
  or edit order is ambiguous (e.g. tied timestamps without authoritative
  ordering), do not admit; retry transient failures, otherwise require
  verifiable evidence or a fresh label. Never treat missing data as no edit.
- Dedup key: `(workspace_id, github, repository_id, issue_number,
  labeled_event_id)`. Persist issue ID/number/URL, repository and installation
  IDs, actor subject, event ID/time, content edit-verification metadata and
  the bounded, immutable, verified label-time title/body snapshot.
  Record the accepted or definitively denied event with its outcome; commit
  accepted dedup state with request, job and wake-up. Issue edits do not revise
  an accepted request.
- The `unlabeled` event that ends an admitted label epoch requests
  [cancellation](#recovery-and-cancellation) of that job only, if its human
  actor is mapped and authorized to cancel. Process it even if a new label was
  added between polls. Unmapped removal does not authorize cancellation;
  record a denial, and the authorized user can cancel via Discord or console.
  Persist removal event ID and decision idempotently; temporary errors remain
  retryable. Removal after a terminal outcome does not undo delivery.
- A new eligible add has a new key and creates a fresh job, not a retry of the
  previous plan. Allow at most one nonterminal label-triggered job per
  workspace/repo/issue. Defer a new eligible event until the previous job is
  terminal, then recheck that the new epoch is still active and authorized.
  A still-present consumed label, closed/reopened issue, or duplicate poll does
  not rerun work. Closing the issue is not a cancellation command.

## Discord intake and manager chat

- Accept human events only in configured workspace channels or their bound
  job threads, and only after mapping the stable Discord user ID. Ignore
  bot/webhook events, unknown users and unbound locations without revealing
  workspace data. Persist stable guild/channel/message IDs (or interaction ID)
  and workspace-scoped Discord source keys. Message edits/deletes are not
  new requests or cancellation commands.
- A plain message in a configured chat channel (including job-thread prose)
  is a manager conversation turn, not a work assignment, even if it mentions
  an issue or contains imperative text. An explicit `/work` interaction
  supplies a request and chooses an allowed project (the bound project's
  default if unambiguous). An issue URL may be supplied as context only if it
  resolves to that project's repository; that interaction is Discord intake,
  not a substitute for the automatic GitHub trigger. Apply the same control
  plane checks for console work submission. Use explicit status, approve,
  reject and cancel actions with workspace-scoped job IDs or a trusted
  thread-to-job binding. Approval actions carry the exact gate token; a chat
  reply such as “yes” never approves anything.
- For each Discord-submitted job, create one status thread under its
  configured source channel, using a bot status message as the thread
  anchor. Other jobs can get a thread only if the workspace explicitly
  configures a private status destination. Persist channel, anchor/message and
  thread IDs, job correlation marker, and last delivered job event sequence.
  Reconcile the anchor/thread by stored IDs or marker before recreating after
  a timeout; if lookup is uncertain, retry the lookup, not creation. Create
  one bot status message inside the thread using the same marker/reconciliation
  rules, then edit it with the latest phase, blocker, gate and result summary.
  Persist its ID separately from the anchor. Disable mentions.
  Failures in Discord delivery are retried independently and are visible in
  the console; they neither duplicate work nor decide job state. Require the
  operator to restrict channel readership to the intended workspace audience.
- Use one manager conversation per `(workspace_id, owner_id)` across Discord
  and console in v1. Owners/operators can submit turns; no adapter may expose
  another user's history by accepting a client-supplied conversation ID.
  Persist ordered user/assistant turns, source IDs, run reference and
  pending/completed/failed status. Serialize turns per conversation and use up
  to the last 20 completed exchanges, capped at 32 KiB of history (newest
  first for selection, chronological in the prompt). A turn may include a
  bounded summary of an authorized job referenced by a job thread. Chat
  sessions have no checkout or repository mutation, publication, approval or
  dispatch tools. A provider failure leaves a visible failed turn and never
  creates a job; replaying the source event returns the existing turn.
  Authorize history reads by both `workspace_id` and the caller's `owner_id`;
  membership or the workspace `owner` role does not grant another member's
  transcript. Deliver Discord chat replies only to the caller's bound DM or
  verified owner-only channel, never a shared status thread or channel. If
  there is no private reply destination, do not accept the turn.

## Lifecycle and gates

Persist job state/version, phase checkpoint, initiating request, resolved
project, base ref and pinned base SHA, effective policy snapshot, current plan
revision, retry counters, hold reason and `resume_phase`/`eligible_at` when
applicable. Snapshot `approval_policy` at intake: `none` (default), `plan`,
or `plan_and_publish`. Reject unknown values; policy changes do not silently
weaken the gates of existing jobs.

| State | Entry and permitted exits |
|---|---|
| `received` | Request admitted; atomically persist `queued` and its wake-up (both transitions may commit in one transaction). |
| `queued` | Start the recorded phase (initially `planning`) when eligible. A transient failure, capacity delay or known quota wait can return active work here with its checkpoint and a future wake-up. A job in this state needs no running phase lease. |
| `planning` | Pin base and accept a valid plan revision; go to `awaiting_approval` for a plan gate or to `running` for `none`. |
| `awaiting_approval` | Persist gate kind and token. Approve current plan → `running`; approve current publication candidate → `publishing`; reject → `rejected`. A pre-dispatch plan revision request supersedes the plan gate and goes to `planning`. |
| `running` | Dispatch and integrate subtasks; all integrated → `validating`. |
| `validating` | Checks and review pass → `awaiting_approval` for `plan_and_publish`, otherwise `publishing`; bounded corrective tasks → `running`. |
| `publishing` | Reconcile push and draft PR; verified delivery → `completed`. |
| `blocked` | Nonterminal operator action required (e.g. unknown quota reset, provider config, integration conflict); authorized retry goes through `queued` to saved phase, after rechecking prerequisites. Refuse retry if cancellation is pending. |
| `completed`, `rejected`, `failed`, `cancelled` | Terminal. `failed` means permanent work failure or exhaustion of the applicable bounded retries; new work requires a fresh request. |

Any nonterminal state can take cancellation; active phases can enter `blocked`
for a repairable prerequisite or `failed` for a terminal error. Before entering
an operator hold, stop or reconcile its active runs and preserve checkpoints.
Approval is a central, authenticated owner/operator action, not worker output.
Atomically bind a one-use plan token to the exact immutable revision and a
publish token to `(plan_revision, validated_head_sha, repository_id, base_ref)`.
A stale, foreign or already superseded token cannot advance the job. Replays
of a committed decision return its result; conflicting decisions fail.
Changing any bound input invalidates the gate. Progress messages/comments are
not publication and do not require a publish gate. Cancellation is a separately
authorized action, not a gate. Merge is not a supported action under any policy.

Gates do not expire by default. An optional positive gate timeout in the job's
policy snapshot gives each opened gate a durable `expires_at` and scheduled
wake-up. At or after that time, reject new decisions and revision requests
against the gate, invalidate it and record a policy-driven cancellation with
reason `approval_timeout`; use normal cleanup to reach `cancelled`. Serialize
expiry and decisions against the same gate/version using database time.
A gate closed before its deadline is unaffected by a stale timeout wake-up.

## Planner contract

The manager starts a distinct planning session via [workers](workers.md) with
read-only access to the pinned base (no delivery credentials) and prompts it
with request/source snapshot, project and base SHA, repository guidance,
allowed paths/operations, configured checks and verified provider/role
options, applicable gates, resource limits, and the schema below. Previous
revisions and redacted validation errors are input for a correction, not mutable
session authority. The only GitHub issue text allowed is the persisted
label-time title and body, as untrusted task data; do not re-fetch them or
include comments, even from mapped users. Treat repository text as untrusted
too. Read the final answer, not tool logs or partial streaming output.

Accept exactly one UTF-8 JSON object, up to 128 KiB, with no prose, code
fences, trailing value, duplicate keys or unknown properties. This JSON Schema
(Draft 2020-12) is the v1 wire contract:

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["schema_version", "summary", "acceptance", "subtasks"],
  "properties": {
    "schema_version": { "const": 1 },
    "summary": { "$ref": "#/$defs/text" },
    "acceptance": { "$ref": "#/$defs/criteria" },
    "subtasks": {
      "type": "array", "minItems": 1, "maxItems": 32,
      "items": { "$ref": "#/$defs/subtask" }
    }
  },
  "$defs": {
    "id": { "type": "string", "pattern": "^[a-z][a-z0-9-]{0,47}$" },
    "text": { "type": "string", "minLength": 1, "maxLength": 1000 },
    "criteria": {
      "type": "array", "minItems": 1, "maxItems": 16,
      "items": { "$ref": "#/$defs/text" }
    },
    "subtask": {
      "type": "object",
      "additionalProperties": false,
      "required": ["id", "title", "instructions", "owned_paths", "depends_on", "acceptance"],
      "properties": {
        "id": { "$ref": "#/$defs/id" },
        "title": { "type": "string", "minLength": 1, "maxLength": 160 },
        "instructions": { "type": "string", "minLength": 1, "maxLength": 8000 },
        "owned_paths": {
          "type": "array", "minItems": 1, "maxItems": 32, "uniqueItems": true,
          "items": { "type": "string", "minLength": 1, "maxLength": 512 }
        },
        "depends_on": {
          "type": "array", "maxItems": 31, "uniqueItems": true,
          "items": { "$ref": "#/$defs/id" }
        },
        "acceptance": { "$ref": "#/$defs/criteria" },
        "suggested_provider": { "$ref": "#/$defs/id" },
        "suggested_role": { "enum": ["implementation", "test", "documentation"] }
      }
    }
  }
}
```

In addition to schema validation, reject blank text, duplicate task IDs,
unknown/self dependencies, cycles, and provider suggestions not in the
advertised eligible IDs. Role/provider suggestions are hints, not authority to
choose an account or start a session. `owned_paths` are literal case-sensitive
repo-relative POSIX paths: a trailing `/` denotes a directory subtree,
otherwise the string denotes one file. Reject absolute paths, globs, control
characters, backslashes, empty/`.`/`..` components, `.git` components
(case-insensitive), symlink escapes, aliases and paths outside project policy.
Two tasks with overlapping ownership (equal files, equal/nested directories,
or a directory containing a file) must have a dependency path ordering them.
Check both sides of renames against ownership. Plans cannot grant permission or
modify project checks, policy, base, or limits.

CI configuration is protected by default. Deny ownership and changes to
`.github/workflows/**` and other CI config paths (including `.circleci/**`,
`.buildkite/**`, `.gitlab-ci.yml`, `.travis.yml`, `azure-pipelines.yml`,
`Jenkinsfile`, and any additional paths designated by the project). This
includes owning a parent directory covering a protected path. Allow only
protected paths explicitly opted in by trusted project policy; enforce this
in planning, permission checks, corrective tasks and integration. The GitHub
App does not request the `workflows` permission unless a project policy
explicitly allows workflow-file changes. Do not grant that permission to
delivery tokens for projects without that opt-in.

Persist schema version, parsed plan, assigned revision (starting at 1),
request/base references, planner attempt, and safe validation outcome. Only
validated candidates get immutable revisions. Allow one correction attempt per
planning cycle on malformed or semantically invalid output; then `failed`
without dispatch. A user-requested revision requires an authorized decision
with feedback while a plan gate is open and before dispatch. Replace its token
and require fresh approval. Once execution begins, the plan revision is fixed;
bounded fixes remain within it, and expanding scope requires a new request.

## Dispatch and permission policy

Each task has a durable `pending`, `running`, `waiting`, `succeeded`,
`integrated`, `failed` or `cancelled` state. Ready means pending (or an eligible
retry) with **all** dependencies integrated. A task records its starting parent
SHA, attempts and checkpoint SHAs, selected provider/model/transport/account,
session reference, sandbox/worktree identity, result commit and reason.
Start all ready tasks up to available capacity, ordered by job enqueue order
then task ID (skip ineligible tasks); no dependent starts on worker success
alone. A terminal task failure prevents its dependents from starting and stops
the job; stop/reconcile other live runs before terminal failure.

Create `munibot/job/<job-id>` from the pinned base and
`munibot/task/<job-id>/<task-id>` from the job head captured at claim. This
ensures integrated dependencies are present; tasks may start from different
heads. Use isolated worktrees/containers for every task; at most one live
attempt owns a task worktree. Reserve global, workspace, provider and credential
account slots atomically before worker start and release on confirmed stop.

| Pool | Sessions | Global cap | Workspace cap | Provider cap | Credential-account cap |
|---|---|---:|---:|---:|---:|
| Work | Planner, delegated workers, reviewer | 4 | 2 | 4 | 2 |
| Chat | Manager conversation | 1 | 1 | 1 | 1 |

These are configurable defaults, not claims about CLI capabilities. Chat
slots are reserved for chat and never loaned to work. At each shared provider
and account boundary, enforce the verified combined concurrency limit and
reserve capacity for the configured chat route before computing effective work
capacity. A shared account verified for only one session cannot host work if
it is reserved for chat; use a separately configured eligible route/account
or surface the configuration blocker rather than queueing indefinitely or
silently switching. Work saturation does not delay a chat start, but the
chat pool's own occupancy, provider unavailability and quota can. Parallel
subtasks require effective capacity greater than one at every scope they
share, including the account when they share one. If temporarily out of
capacity, wait without starting a session or charging an attempt and wake
on slot release or a periodic scan.

Resolve the requested route from project/workspace configuration, considering
the allowed suggestion only if the configured routing permits it. Apply
[worker selection](workers.md#provider-and-transport-selection) for readiness,
capabilities, ACP/explicit headless, and the optional uncovered-model OpenCode
route. Record requested and selected route, verified capabilities and the
reason; a missing or unverified CLI/transport blocks with typed diagnostics,
not silent fallback. Retry eligible transient failures on the same route
unless the explicit quota policy applies.

- Default allow: read ordinary in-scope repository files; write only owned
  paths for a delegated task; run local checks and ordinary development
  commands in the sandbox under its path, process, resource and egress
  allowlists. Planner/reviewer sessions get read-only repository access;
  workers have no authority over the job branch or remote.
- Default deny: secret/credential reads, writes outside owned paths, access
  outside the worktree except sandbox runtime resources needed to execute
  approved tools, symlink/path escape, host or other tasks' resources, changes
  to global/system configuration or network/firewall policy, unlisted network
  access, remote Git writes, and unknown/ambiguous operations. No elevated
  permission can be inferred from a job approval. Local Git writes, if
  exposed, are limited to the task checkout/branch, not arbitrary refs or
  settings.
- Normalize and scope-check the actual operation and paths; evaluate against
  the active attempt and policy before responding. Persist an idempotent audit
  record keyed by attempt/request ID, with operation, allow/deny and reason.
  Deny expired/unknown requests or unavailable policy; required denial fails
  the attempt, optional denial may continue. Refuse transports without
  required mediation. Permission prompts are not isolation: use sandbox
  controls and recheck all produced changes before accepting them. Keep the
  native CLI credential risk and constraints from [workers](workers.md#credentials-isolation-and-threat-limits).

## Integration, validation, and publication

1. **Integrate.** On successful task completion, collect a durable commit on
   the task branch. Require linear ancestry from the recorded parent and
   check every new commit and the net diff against owned paths and project
   policy (including file types, modes, and rename endpoints). An empty task
   diff (for example a corrective task that finds nothing to change)
   integrates as a no-op that leaves the job head unchanged and creates no
   merge commit; validation of the full candidate remains the gate. Serialize
   integrations per job. Prepare the merged commit without changing the job
   ref; persist expected old head, source commit and resulting SHA before
   advancing that ref from the expected head. Mark the task integrated only
   after confirming the ref update. Reconcile this record before another
   integration starts: the old head is retryable, the expected result is
   success, and any other head blocks for investigation.
   Never accept extra history/changes from outside the attempt. A conflict
   leaves the job head unchanged, preserves evidence and blocks; operator
   retry may rerun the conflicting task against the current head in its scope,
   not accept an unchecked resolution.
2. **Validate.** When all tasks are integrated, freeze the candidate SHA and
   run the ordered configured checks (argv, working directory and timeout
   from trusted project config) in an isolated checkout of that SHA without
   provider or delivery credentials. Record check command ID, exit/timing
   and bounded output. Require a distinct read-only reviewer session
   with the full diff from pinned base, acceptance
   criteria and check results. Select a verified configured different-provider
   route not used by the implementation when available; otherwise use a
   distinct session on the configured primary reviewer route and record why.
   This is route selection before startup, not fallback after a failed start.
   Require one JSON object with only `verdict` (`pass` or `changes_required`)
   and `findings` (array of up to 16 nonblank strings, up to 1000 characters
   each; empty for `pass`, nonempty for `changes_required`). Reject duplicate
   keys and extra output. A missing/invalid verdict is not a pass.
   All required checks and review must pass on the same exact SHA. A job with
   no net change is `failed` (`no_changes`), not an empty PR.
3. **Fix.** Allow at most two corrective rounds per job. Record round, failed
   checks/findings, and corrective task IDs. Generate bounded corrective tasks
   using the subtask contract and semantic checks, with IDs unique across the
   job and dependencies within the round; restrict writes to the union of the
   approved plan's paths (the accepted plan for `none`). Integrate
   like other tasks, then rerun the complete checks and review. Invalid or
   out-of-scope fixes, or remaining failures after the budget, fail the job
   with evidence and no publication. Infrastructure or quota failures in the
   validator do not count as a code-fix round.
4. **Publish.** After validation and any gate, the control plane (not a
   worker) verifies authorization, trusted target and exact validated SHA,
   pushes only the job ref to the configured repository and opens a **draft**
   PR against the allowed base ref. Use `Refs #<number>` for in-repository
   issue work (GitHub or explicitly linked Discord work), plus job marker and
   validation summary. No force-push, ready-for-review toggle, merge, or
   base-branch write. Unexpected remote head, base target mismatch, or an
   existing PR that was manually closed or made non-draft blocks unattended
   delivery; do not overwrite or create a replacement.
5. **Project status.** For GitHub intake, create one bot issue comment per
   job and edit it as state changes (including the PR link and safe
   blocker/terminal reason). Use a stable marker containing the job ID; new
   label epochs get separate comments. Comment failure is visible and retried
   independently; it does not repeat or undo verified draft publication.

Persist a delivery intent before each GitHub write, with operation key
`(workspace_id, job_id, effect_kind)`, target, expected revision and status
(`pending`, `uncertain`, `confirmed`), plus the last applied sequence for
updates. Record pushed ref/SHA, PR ID/number/URL and issue comment ID.
On retry/crash, query the remote ref, repo/head/base and PR marker, or the
App-authored comment marker before writing again. Never adopt an unrelated
result. If absence cannot be verified or several matches exist, hold delivery
with diagnostics rather than guessing. Mark `completed` only after verifying
the expected remote SHA and draft PR. A notification failure is separate.

## Quota and retry

Persist bounded usage observations deduplicated by attempt/event sequence,
indexed by provider/account, with model if known, timestamp/window, value/unit
or `unknown`, provenance/confidence and completeness. Never infer usage or
reset time from prose or runtime. Maintain a provider/account limit record
with reported scope (model/provider when supplied), last observation,
reset/retry deadline (nullable) and affected jobs. Detect limits only from
typed `Quota`/`RateLimited` signals or adapter errors; discard duplicate/stale
signals without clearing a newer active hold.

Stop and checkpoint an affected attempt, release its slot after cleanup and
pause further matching starts. Independent unaffected tasks may continue.
When no runnable work remains, a job with known reset/retry deadline enters
`queued` with a wake-up no earlier than the deadline; store the exact
phase/task to resume. Unknown reset enters `blocked` when no other work can
progress; wait for an authorized retry or a verified provider update, not a
guessed reset. Persist and restore holds across restart. A reported temporary
rate limit without a hint can use bounded same-route transient retries, but
not invent a quota reset.

Reroute only when a configured quota rule names an ordered list of alternate
**native** routes for the affected role/account, and a route is currently
eligible under [worker selection](workers.md#provider-and-transport-selection)
and has no active limit. Persist the original signal, rule, chosen route and
reason. Use a fresh attempt at the durable repository checkpoint, never
transfer CLI session references. Otherwise wait or block as above. OpenCode
and direct API are never quota fallbacks. Each alternate route is tried at
most once per limit incident.

Transient network/startup/adapter failures use at most two automatic retries
per operation after the initial attempt (default backoff 5s, then 30s;
respect later explicit retry hints). Capacity and explicit quota waits do
not consume this transient budget. Permanent auth/configuration/capability
errors require operator action or fail closed; exhausted transient retries
fail the job for required work. Retry preserves attempt history and counters
unless the operator explicitly retries a blocked prerequisite. Notifications
use a separate budget and report exhausted delivery independently.

## Recovery and cancellation

- Claim runnable phases/runs with a DB-backed lease `(owner, expiry,
  fencing_token)`; default TTL 60s, heartbeat every 20s, compare against
  database time. Persist attempt identity, slot reservation, branch/worktree
  and container ownership metadata before creating resources. Renew only
  with the current token, and fence stale workers from committing transitions,
  updating shared refs or initiating external effects. Stop a run on loss of
  its lease. Do not free its slot or start replacement work until the old
  process is confirmed stopped or safely reattached.
- At startup and every 30s by default, scan outstanding wake-ups, expired
  leases, resource intents and uncertain external effects. Restore missing
  wake-ups from durable checkpoints, including configured gate expiry
  deadlines; otherwise do not wake gates. Reconcile only
  resources tied to matching workspace/job/attempt records. Verify observed
  sandbox identity, ref and checkpoint before resuming the exact session with
  [verified resume](workers.md#concurrency-cancellation-and-recovery). When
  resume is unsupported or expired, preserve the old attempt and use a new
  attempt from the last verified commit. Never treat uncommitted changes as
  completed work; preserve safe diagnostics or a patch if configured.
  Uncertain ownership, refs, or cleanup block the affected work. Clean terminal
  and expired orphan resources only when attributed, inactive, and evidence
  retention is satisfied; never delete active or unrecorded worktrees.
- Store cancellation intent, actor, source and time independently of job
  state. The first accepted intent stops claims, retries and new publication
  effects (terminal job cancellation is a no-op). Refuse retry requests once
  cancellation is pending, including when cleanup leaves the job `blocked`.
  Signal runs, wait up to the configured grace period (default 10s), terminate
  the process group/container if needed, and confirm local stop before
  marking `cancelled`. Preserve
  requested, policy-safe evidence before cleanup; if local stop cannot be
  confirmed, show `blocked` with cancellation pending and keep reconciling,
  never dispatch new work. Provider-side cancellation/billing may be unverified
  and must be reported as such.
- Serialize cancellation and delivery intent claims against the job version.
  An already-issued write can still succeed after cancellation: reconcile it,
  persist and report any branch/PR links, and do not automatically delete or
  close them. No new push or PR creation may start after cancellation is
  accepted. If already completed, cancellation does not reverse delivery.

## Acceptance scenarios

Use fake integrations, workers and clock to assert these at the component
boundaries without live accounts:

| Owner | Observable scenario |
|---|---|
| GitHub intake | A mapped label-event actor (not author/assignee) starts one job across repeated scans; absent history, an unmapped actor, or an assignment alone does not. A mapped unlabel cancels even between polls, and a new authorized add runs once after the old job stops. Incomplete reads do not synthesize removals. |
| GitHub edit race | After a mapped user labels an issue, a second user edits its title or body before the poll. Neither version is admitted from that epoch; a fresh authorized relabel admits the updated snapshot once. Unverifiable edit order also prevents admission. |
| Discord/chat | Plain text never creates work; replay of `/work` yields one job/thread even across timeouts. Console and Discord share history only for the same `(workspace_id, owner_id)`. A second member in the same workspace cannot read the first member's transcript by ID, via chat, or in a shared Discord thread. |
| Lifecycle | `none` skips both gates; `plan` gates dispatch only; `plan_and_publish` gates both. Gates remain open indefinitely by default; a configured timeout cancels with no further dispatch/publication, rejects late decisions, and refuses retry while cleanup is pending. Rejection, stale tokens, or revoked authorization cannot publish. Duplicate wake-ups do not repeat transitions. |
| Planner input | For a labeled issue with comments, including one by a mapped user, the planner gets only the immutable label-time title/body and issue reference; later edits and comments are absent. An explicit Discord issue link contains reference metadata only. |
| Planner | Valid JSON yields an immutable revision; extra keys, duplicate keys/IDs, out-of-scope paths, cycles, or unordered path overlap never dispatch. An authorized pre-dispatch revision invalidates the former gate. Owning a workflow, a protected CI config, or its parent fails without opt-in; the App does not request `workflows` permission without a project opt-in. |
| Dispatcher | With default work caps `4/2/4/2`, default chat caps `1/1/1/1` and a shared provider/account verified for three sessions, two independent tasks in one workspace use distinct sandboxes and a chat turn starts in the reserved slot. A third task waits; a dependent waits until its predecessor is integrated. Missing capabilities do not switch routes; out-of-scope changes or permissions are refused. |
| Validator/publisher | A failed check or review cannot publish; fixes rerun full validation and stop after two rounds. A lost push/PR/comment response is reconciled to one draft and one issue comment; no operation merges or writes the base ref. |
| Quota | Reported reset survives restart without consuming attempts; unknown reset blocks; only an explicit eligible native alternate starts, with reason and intact history. |
| Recovery | Crash after claiming or integrating work cannot cause double execution or stale commits. Unsupported resume starts a new attempt from a checkpoint. Cancellation with an uncertain PR response records any existing draft and prevents new publishing. Cleanup leaves active and unattributed resources intact. |
