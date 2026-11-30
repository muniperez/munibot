# MuniBot repository instructions

MuniBot is an open-source, self-hosted, always-on semi-autonomous software engineer written in Go. Users talk to it through chat channels and assign it work. It delegates that work to subagents running the user's native agent CLIs.

- Start with the README, `docs/architecture.md`, and the specs under `docs/specs/`.
- Keep changes focused. Keep behavior and tests together, and run the affected `go` checks (`go build ./...`, `go vet ./...`, `go test ./...`) before opening a PR.
- v1 is single user. Design every data model, API, and spec so multi-user support can be added later without changing ownership semantics.
- Prefer existing open-source libraries and tools over custom implementations.
- Keep operator credentials, provider tokens, and hosted state out of this repo. Use synthetic fixtures and example configuration.

## Agent workflow

Every session has one **coordinator**: the agent the user starts, running in a high-reasoning mode. The coordinator plans, specifies, dispatches, reviews, and integrates work. It does not implement work itself unless no subagent can do it.

### Work ledger

- GitHub issues in `muniperez/munibot` are the source of truth for coordination. Search for an existing issue before creating one.
- Before any implementation, the coordinator creates or updates an issue for it, then assigns that issue to a subagent.
- For a feature, write a spec under `docs/specs/` describing its behavior, scope, and acceptance criteria. Then open a coordinator issue with the spec path, and create native GitHub sub-issues for implementation.
- For a bug, open an issue with observed and expected behavior, reproduction steps when known, and acceptance criteria. Split a larger fix into native sub-issues.
- Write each issue so an agent can pick it up without the original chat. Include the expected outcome, current behavior and relevant code or evidence, scope and boundaries, file or package ownership, dependencies, and observable acceptance criteria with verification steps.
- Add an effort and complexity note, such as **Small / low complexity**. Call out factors that change the assignment, such as multiple components, migrations, UI verification, or live operations.
- Use labels: `type/spec`, `type/epic`, and `area/*`. Assign v1 work to the `v1` milestone.
- Record assignments, blockers, decisions, status, PR links, and verification results on the issues.

### Swarm and parallelism

Optimize all work for a swarm of agents. Maximize parallel work.

- Split work into the smallest independently mergeable issues with non-overlapping file or package ownership. Prefer stable interfaces and contracts first, so implementations can proceed in parallel against them.
- Model dependencies explicitly as sub-issues and `Blocked by #N` references. Dispatch every unblocked issue at once. Dispatch dependent issues as soon as their prerequisites merge.
- Run each subagent in its own branch or git worktree. Never let two agents edit the same files concurrently. If overlap is unavoidable, serialize those issues.
- Run independent research, review, and validation agents in parallel with implementation.

### Model selection

The coordinator picks the model for each subagent based on the issue's effort and complexity.

- Use the lowest-cost model that can reliably complete the issue. Use faster, cheaper models for bounded edits, stronger reasoning models for design-heavy or cross-cutting implementation, and vision-capable models when UI inspection is central.
- In Copilot, Fusion is a valid choice for subagents when available.
- Use a different model or provider for review and validation than the one used for implementation when practical.
- Record the chosen agent and model in the issue's start comment.

### Issue status comments

- **Started.** When an agent picks up an issue, comment before implementing. Identify the agent, model, and a host label or stable session ID.
- **PR ready.** When work is ready to merge, comment with the PR link, verification results, and any remaining prerequisites.
- **Coordinator takeover.** When the coordinator closes a subagent's PR and takes over, comment with the closed PR link and next steps. Keep the issue open while work remains.

### Integration

1. The coordinator owns the coordinator or bug issue. It creates an integration branch, commits any spec there, and opens a draft PR against `main`. It links the PR and the in-scope issues to each other.
2. Each subagent branches from the integration branch, pushes only its own branch, and opens a focused PR with the integration branch as base. Reference the issue (`Refs #123`) and include verification results. Record blockers and new follow-up work on GitHub.
3. The coordinator reviews each child PR, verifies its checks and acceptance criteria, merges it into the integration branch, and records the merge on the issue. Put closing references on the integration PR.
4. Never push to `main`, force-push shared branches, or merge to `main` unless the user explicitly asks.

### Independent validation

1. After integration, the coordinator opens a `Work validation` issue linked to the parent issue and integration PR. List the acceptance criteria, scenarios, and expected results.
2. A validator subagent that did not implement the work uses that issue as its test plan. It runs the automated tests and exercises the affected flows. It records the tested commit and results on the issue.
3. For each finding, the validator opens a linked bug issue. The coordinator assigns the fix to an implementation agent, merges it, and sends the new revision back to the validator. Repeat until the validator accepts.
4. After acceptance, mark the integration PR ready for review and hand it to the user with links to the tracking and validation issues. Merge only if the user explicitly authorized it.

## Generated artifacts and cleanup

- Put intermediate output under `.local/artifacts/`, which is git-ignored. This includes logs, traces, coverage, screenshots, and agent reports. Never commit it.
- Reuse one directory per check, such as `.local/artifacts/<check>/`, and clear it before rerunning.
- Check `df -h` before heavy builds. If less than about 5 GB is free, clean up your own artifacts first. If that is not enough, record a blocker instead of deleting other agents' work.
- After a child PR is merged or closed and its agent has stopped, the coordinator runs `git worktree remove` and `git worktree prune`. Never remove a worktree with uncommitted or unpushed work.
