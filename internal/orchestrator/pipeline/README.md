# Job pipeline wiring

Use `*pipeline.Pipeline` as `queue.Options.Handler`. The current queue
registers one River worker per **wake-up kind**, not per phase. `job.advance`
reloads the job and runs only the current stage; `gate.expire` handles policy
deadlines independently. When wiring the cycle (queue → pipeline → queue),
build the queue with a forwarding handler and set its target before starting
River. Real `notify.job` events call the optional `Notify` handler and
queue a separate issue-status projection. The projection uses a dedicated
key on the same wake-up kind and never calls `Notify`, even on retries.
`delivery.reconcile` looks up already-recorded remote effects by
**job** ID under the job lease. It never writes to GitHub. Missing uncertain
effects use River's bounded retry budget and periodic recovery; an empty
lookup never authorizes `job.advance` to re-create a draft or issue comment.
`job.advance` may retry an exact-SHA branch push with a checked remote head.
Forward `chat.turn` through
the optional `Chat` handler.

- Set `queue.Options.AdvanceTimeout` above the longest configured stage
  (default six hours). This is separate from the renewable job lease and
  allows River to recover abandoned attempts.
- Use the same PostgreSQL transaction context for the store and queue. Wire
  lifecycle's `OpenGate`/`ExpireGate`, `pipeline.DispatchStore(store, queue)`
  for the dispatcher, and the same queue on `validate.Service`. This commits
  the plan, tasks, gate or stage transition, and wake-ups together. Dispatch
  owns its own lease; the pipeline owns the lease around every other phase.
- Supply `worktree.Manager` as `Base` (with the scoped installation-token
  callback). The pipeline pins the configured fetched upstream branch.
  Supply a `PlanningHost` that selects an eligible planner route and calls
  `planner.Planner.Plan` with a pinned, read-only checkout, durable attributed
  attempt numbering, sandbox limits, and cleanup confirmation. Preserve
  structured provider signals at the host; the planner result only exposes
  terminal typed errors and cleanup status, not limit event deadlines.
- Wire `quota.Tracker` and `dispatch.QuotaSignals`. Known resets are
  scheduled without charging transient attempts; unknown resets block.
  Configure any native quota alternates only when the host can explicitly
  authorize and persist the route change; this pipeline does not silently
  switch routes on a reroute decision. Review hosts can report a
  `pipeline.Hold` before starting an attempt.
- Wire the validator's trusted mirror, pinned checkout, isolated reviewer
  host, and redactor (see `../validate/README.md`). Wrap its GitHub delivery
  in `pipeline.FenceDelivery(store.Jobs(), delivery)`. Supply the delivery
  adapter's installation client, `RepoDir` and App bot identity. GitHub
  writes still require the validator's durable claim and authorization.
- Wire the recovery service's stop/ownership verification as `Stop`.
  Unverified cleanup never authorizes replacement work or a cancelled
  terminal state. Cancellation only reconciles already recorded
  publication effects; it never starts a new push or draft PR.
  Recovery also restores missing or discarded wake-ups and reconciles
  stale attempts. Compose `postgres.NewCapacityStore(db)` as `Store.Capacity()`
  and pass it as `recovery.Dependencies.Slots`; chat and dispatch must share
  that same transaction context with run creation. Idle gate cancellation and gate decisions are owned by
  lifecycle; `revise` is not currently supported.
