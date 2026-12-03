# Integration, validation, and draft delivery

The pipeline calls `Service` with a live **job** lease fence and a context
cancelled on lease loss. Task dispatch and approval decisions are separate.

- `Integrate` accepts a persisted successful task result on its deterministic
  `TaskBranch`. It verifies each commit and both sides of any rename, writes a
  recovery intent, then compares and swaps the job ref. It reconciles the
  previous intent before starting another integration. An empty task result
  (original or corrective) integrates as a no-op: the intent records the
  unchanged head, no merge commit is created, and the task becomes
  integrated. Validation of the full candidate then gates publication, and
  a candidate with no net change fails with `no_changes`.
- `Validate` runs trusted configured checks in order and reviews the same
  pinned SHA. Configure a redactor for diffs, findings, and check output.
  At most two corrective rounds are persisted using the approved task
  paths. A passing result binds a certificate to the candidate and trusted
  project settings. Only `plan_and_publish` opens a publish gate.
- `Publish` rechecks authorization, certificate, target, head and any
  required approval. It looks up prior effects before writing and only
  pushes the job branch and creates an open draft. Cancellation permits
  reconciling prior writes but does not permit new publication. Report
  delivery precondition errors as operator holds, not unconditional retries.
- `SyncIssueStatus` independently maintains one App-authored comment for
  the job. A lost comment response does not repeat draft publication.

Composition supplies the trusted mirror path (`GitCLI`), pinned disposable
checkout (`SandboxChecks`), and a reviewer host (`RouteReviewer`). The host
claims a review slot and attributed attempt before starting the selected
worker with a read-only checkout. The registry chooses a verified provider
before startup; a failed session never switches providers. GitHub lookup
adapters must not report absence unless a prior effect can safely be retried.
