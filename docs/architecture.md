# MuniBot architecture

**Status:** Proposed v1 architecture
**Tracking:** [#1](https://github.com/muniperez/munibot/issues/1)
**Related design specs:** [identity and roles](https://github.com/muniperez/munibot/issues/2), [worker adapters](https://github.com/muniperez/munibot/issues/3), [seed and tailnet access](https://github.com/muniperez/munibot/issues/4)

## Purpose and constraints

MuniBot is an open-source, self-hosted, always-on software engineer. A user sends work through a chat channel, or a mapped user adds the `munibot` label to a GitHub issue (assignment alone does not trigger intake). MuniBot should produce a useful engineering outcome—typically a reviewed draft pull request—not merely run a command and return its output.

The v1 target is one user operating one MuniBot instance on a VPS. The architecture must preserve user and workspace ownership boundaries so a future multi-user edition does not have to retrofit ownership into existing records. Each operator hosts and controls their own instance; MuniBot is not a hosted service.

Key constraints:

- Implement the control plane in Go and package it as a `munibot` CLI/daemon.
- Use the user's installed, authenticated native agent CLIs and their subscriptions where supported. Provider availability, terms, quotas, and capabilities vary; MuniBot must report these differences rather than promise uniform behavior.
- Start with Discord for conversation and GitHub issues for engineering work.
- Prefer established open-source components and narrow adapters over reimplementing queues, provider protocols, or chat APIs.
- Keep the operator's instance private by default. The proposed console is served over a Tailscale network using `tsnet`; it does not require a public application domain.

## System context

```mermaid
flowchart LR
    User[Operator: desktop or phone]
    Discord[Discord]
    GitHub[GitHub: issues and pull requests]
    Tailnet[Tailscale network]
    subgraph Host[Operator's VPS]
        Console[Private web console / PWA]
        Bot[Discord gateway]
        Intake[GitHub issue intake]
        Core[Go control plane]
        Queue[(PostgreSQL + River)]
        Sandbox[Isolated task workspaces]
        Workers[Native CLI worker adapters]
        Repo[Git worktrees and branches]
    end
    User -->|private HTTPS| Tailnet --> Console
    User <-->|chat, status, approvals| Discord
    Bot <-->|Discord API| Discord
    Intake <-->|GitHub API| GitHub
    Console --> Core
    Bot --> Core
    Intake --> Core
    Core <--> Queue
    Core --> Sandbox
    Sandbox --> Workers
    Sandbox --> Repo
    Repo -->|draft PR and status| GitHub
    Workers -->|provider CLI sessions| Providers[Configured agent providers]
```

The web console, Discord, and GitHub are separate interfaces to the same control plane. They must not implement independent job state or bypass authorization. Tailscale controls reachability to the private console; MuniBot still authenticates the request and applies its own authorization policy.

## Components and responsibilities

| Component | Responsibility | v1 implementation direction |
|---|---|---|
| `munibot` CLI | Seed, configure, inspect status, run or supervise the service | Go command tree; seed plan/apply uses a reviewed, resumable plan |
| Control plane | Owns domain logic, authorization, job lifecycle, policy, and service interfaces | Go packages with explicit interfaces; adapters are replaceable |
| Discord gateway | Receive user messages and commands; deliver progress, approval requests, and results | `discordgo`; map Discord stable user IDs to MuniBot principals |
| GitHub intake/delivery | Discover issues labeled `munibot` by mapped users, report progress, publish results and draft PRs | GitHub App via `go-github` and `ghinstallation`; use private-safe polling initially unless webhook reachability is intentionally configured |
| Orchestrator | Turn a request into a plan, dispatch independent subtasks, coordinate agents, collect results, and decide whether work meets acceptance criteria | Manager runs through a configured native CLI; durable coordination state is outside the model session |
| Scheduler/queue | Persist and execute asynchronous jobs, retries, leases, and concurrency limits | PostgreSQL with River; queue jobs are wake-ups, not the sole record of business state |
| Worker adapters | Run an agent session through a provider's native CLI, normalize events and capabilities | Prefer ACP (`coder/acp-go-sdk`) where supported; provider-specific headless mode is an explicit adapter path |
| Task sandbox | Give each engineering task an isolated checkout and execution environment | Docker SDK plus a dedicated Git worktree; no shared writable checkout |
| Store | Persist ownership, source references, plans, runs, events, and state transitions | PostgreSQL; persist only required metadata and bounded logs, not arbitrary secrets |
| Private console | Configure the instance and providers, inspect jobs/runs, review plans and results, and chat with the manager | Private HTTPS over `tsnet`; responsive web app/PWA for desktop and mobile |
| Identity and policy | Resolve external identities to MuniBot users and enforce workspace roles and action policy | `Authenticator` interface; Tailscale identity for console in v1, explicit mappings for Discord/GitHub |

### Package boundaries

Keep the domain model and orchestration independent of Discord, GitHub, Tailscale, Docker, River, and any specific model provider. Define ports for identity, work intake, notifications, durable queueing, worker sessions, sandbox lifecycle, and Git operations; implement each as an adapter. A provider adapter reports its actual capabilities rather than pretending all CLIs support the same operations.

The daemon can initially be one process and one deployable unit. Package boundaries are for testability and future replacement, not a reason to introduce microservices. Long-running worker processes and sandbox containers may be separate OS/container processes, but they remain controlled by the daemon.

## Engineering work flow

```mermaid
sequenceDiagram
    actor U as User
    participant I as Discord or GitHub intake
    participant C as Control plane
    participant DB as PostgreSQL / River
    participant O as Orchestrator
    participant S as Task sandbox
    participant W as Native CLI workers
    participant GH as GitHub

    U->>I: Work request or mapped user adds munibot label
    I->>C: Normalized request + verified source identity
    C->>C: Authenticate, authorize, deduplicate
    C->>DB: Persist request and enqueue durable job
    DB-->>O: Job becomes available
    O->>DB: Load job, workspace, project, policy
    O->>W: Ask manager to inspect request and propose plan
    W-->>O: Plan with bounded subtasks and acceptance criteria
    O->>DB: Persist plan and required approval state
    O-->>I: Report plan / request approval when policy requires
    U->>I: Approve or reject, if required
    I->>C: Authenticated approval decision
    C->>DB: Record decision and enqueue execution
    O->>S: Create isolated worktree and sandbox per task
    O->>W: Dispatch independent subtasks to available workers
    W-->>O: Events, changes, tests, blockers, results
    O->>O: Reconcile results, review against acceptance criteria
    O->>S: Run required checks; request fixes or consolidate
    O->>GH: Publish status and draft PR when policy allows
    O->>DB: Persist outcome, links, and final state
    O-->>I: Report outcome and next action
```

The manager decomposes work into independently mergeable tasks with explicit file/package ownership and dependencies. Dispatch all ready tasks concurrently, but serialize conflicting work. A reviewer/validator should be a distinct worker session and, where practical, a different model/provider from the implementation worker. The manager remains responsible for task completion; delegating a command is not itself success.

User approval is policy-controlled. The system must support approval gates before execution and before external side effects. Exact defaults—especially whether v1 may create a draft PR without a second approval—belong in the orchestration and worker specs. Destructive operations and actions outside the assigned repository must never be silently inferred from an issue.

## Durable records and ownership

PostgreSQL is the source of truth for MuniBot state. River provides durable job delivery, retry, and worker coordination. Treat queue messages as references to records, not as the only copy of a request or result. Persist every user/workspace-owned entity with `workspace_id` and the appropriate owner/creator identifiers from the beginning; a single-user deployment still creates a workspace and membership.

The initial logical records are:

- **Users, principals, workspaces, memberships:** internal identity, linked provider identities, and workspace roles. External login names are display data, not primary identity keys.
- **Projects and integrations:** repository identity, allowed branches, GitHub installation reference, Discord configuration, and policy. Store secret references, not credentials.
- **Requests and source events:** normalized work request, source (`discord` or `github`), stable external event/reference, requester, and deduplication key.
- **Jobs and plans:** lifecycle state, priority, plan revision, subtasks, dependencies, approval requirements, and acceptance criteria.
- **Runs and worker events:** attempt number, selected adapter/model, session reference, timestamps, bounded event/output metadata, usage/limit signals, and failure category.
- **Artifacts and results:** branch/commit/PR references, test summaries, and links to bounded logs. Large or sensitive files should not be copied into the database by default.
- **Audit events:** actor, workspace, action, target, decision, and timestamp for security-sensitive changes and approvals.

The exact schema and role matrix are defined by [issue #2](https://github.com/muniperez/munibot/issues/2). Every adapter derives workspace and actor context from the authorized request; it must not trust a workspace identifier supplied by a chat message or repository content.

## Job lifecycle and recovery

Persist explicit state transitions, at minimum:

`received → queued → planning → awaiting_approval → running → validating → publishing → completed`

Terminal or holding states include `rejected`, `blocked`, `failed`, and `cancelled`. Approval may be skipped only when the configured policy allows it. A job may return to `queued` for a retry or quota wait, retaining its attempt history.

- Use a stable source-event deduplication key so Discord retries, GitHub redelivery, or polling do not create duplicate jobs.
- Commit the domain transition and queue intent atomically where possible (transactional outbox if the selected queue integration cannot make that atomic).
- Make each external side effect idempotent: record GitHub comment/PR identifiers and reconcile before retrying after an uncertain response.
- Run workers with leases/heartbeats and bounded retries. A daemon restart must recover queued jobs and identify expired runs.
- Save plan revisions, subtask states, worker session references, and commit checkpoints. Resume a worker session only when its adapter supports reliable resume; otherwise start a new attempt from the last recorded repository state.
- On cancellation, stop child processes and containers, persist the result, and clean the task worktree only after preserving any requested patch or diagnostic evidence.
- Reconcile orphaned containers/worktrees on startup and through a periodic cleanup task. Never delete an active or unrecorded worktree.
- Distinguish permanent errors (invalid configuration, authorization denied) from retryable errors (network failure, provider throttling). Quota exhaustion pauses or reroutes only to another explicitly configured and available native CLI; do not silently substitute OpenCode or a direct API.

## Security boundaries

Repository content and generated code are untrusted input. Agent-produced shell commands and tools are untrusted execution. The daemon, database, host credentials, and other tasks must be outside the task's writable boundary.

- Give every task a separate container and worktree; apply resource limits and a defined network policy. Never expose the Docker socket to an agent.
- Do not put credentials in the repository, prompt, logs, or generated artifacts. Use narrowly scoped GitHub App installation tokens and short-lived credentials where the provider supports them.
- Native CLI authentication is a material security constraint: a CLI may need a logged-in home directory while also running tools against untrusted repository code. A read-only mount prevents modification, not reading or exfiltration. Isolate each provider CLI home, minimize its credential scope, restrict egress where feasible, and document the residual risk. Do not claim that a read-only credential mount makes the sandbox safe.
- Permission requests from workers are evaluated by MuniBot policy. Unknown or unsupported operations fail closed; approval and denial are auditable.
- The private console uses authenticated requests and explicit workspace authorization. Tailscale ACLs are an outer network boundary, not application authorization. Discord and GitHub requests must be mapped to a MuniBot principal and checked against the same policy.
- Keep secrets out of logs and telemetry; redact provider output before persistence when it may contain credentials.

The worker and seed specs must resolve the practical credential and sandbox details before implementation.

## Deployment and operations

The v1 deployment is a single operator-managed VPS, initially Hetzner, running MuniBot, PostgreSQL, and Docker. The seed command should produce an explicit plan and digest, require approval to apply it, and keep a resumable journal. The daemon joins the operator's tailnet through `tsnet`; the console is private HTTPS and needs no public application port or custom domain. Tailscale SSH can be used for host maintenance. See [issue #4](https://github.com/muniperez/munibot/issues/4) for enrollment, certificates, and alternatives such as Headscale or a public-domain setup.

Back up PostgreSQL and the MuniBot configuration/secret references. Do not treat ephemeral containers or in-memory state as durable. Expose health/readiness and structured, redacted logs to the operator; alert on queue backlog, stuck leases, repeated provider failures, and disk pressure. Document restore and upgrade procedures before calling the VPS install production-ready.

## v1 scope and exclusions

**Included:** Go CLI/daemon; one-user/one-workspace operation; Discord conversation; GitHub issue intake and draft-PR delivery; available native CLI workers; durable orchestration; isolated task execution; private console and maintenance access; resumable VPS seed.

**Not included:** hosted multi-tenant SaaS, billing, public user signup, collaboration across independently hosted instances, additional chat or issue trackers, custom model training, or a bespoke model API layer. The ownership model and adapter boundaries should allow future expansion without requiring these in v1.

## Acceptance criteria

- The design preserves a single deployable Go control plane while isolating provider, channel, queue, storage, and sandbox integrations behind replaceable interfaces.
- The normal engineering path from a GitHub issue through planning, approval policy, parallel subtasks, validation, and a draft PR is specified.
- The corresponding Discord path can create work and receive progress/results without creating a second source of truth.
- Persisted records and authorization checks are workspace-scoped from v1, with no identity based solely on mutable login names.
- Restart, duplicate intake, retry, quota exhaustion, cancellation, and orphan cleanup behavior are specified.
- The design states the trust boundary and residual risk of running native authenticated CLIs against untrusted repositories.
- The identity, worker-adapter, and seed details deferred to issues #2–#4 are linked rather than silently assumed.
