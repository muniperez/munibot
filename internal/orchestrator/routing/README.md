# Worker routing

Construct a `routing.Service` from validated `config.Workers`, one
`Registration` per available account and transport, the quota tracker, and
trusted sandbox/start options. The registration's probe worker checks the
live CLI, account, model, and policy requirements. Its separate build function
must configure the same adapter for the container executable, working
directory, and credential mount, and use only the supplied sandbox launcher.
Use runtime provider IDs for sandbox credential maps and quota rules (`claude`
in configuration is `claude-code` at runtime).

- Give dispatch the service as both `Routing` and `Selector`: `Resolve`
  negotiates the transport, while `Select` re-verifies that exact identity.
  Keep dispatch's `Signals` quota checks; they handle scheduling on the pinned
  route and recheck the hold when reserving a slot.
- For planning, use `Route`, then `SelectPinned`, `WorkLimits`, and `Bind` in
  the isolated host. For review, use `Reviewer(host)` with the isolated review
  host. Both count against the work pool.
- For chat, provide a dedicated absolute scratch directory, never a project
  checkout. `ChatTarget` uses the workspace primary only and caps chat
  occupancy independently. Work reserves the primary's provider/account
  share even while chat is idle. Set `ProviderConcurrency` only when the
  combined limit is verified; multiple login accounts do not imply additive
  provider capacity.

Routes can prefer attested ACP over their configured headless mode, but
authentication, model, and policy errors do not enable provider substitution.
A held initial route can switch only if quota authorizes a later configured
native candidate and it is still eligible. Routing logs the reason and both
identities for this selection; hosts persist the selected attempt identity.
A pinned attempt cannot switch. `SelectModel` is for trusted callers with an
explicit model request. The v1 planner's provider hints do not authorize a
model choice or OpenCode fallback.
