# MuniBot

MuniBot is an open-source, self-hosted, always-on semi-autonomous software engineer written in Go. You talk to it through chat channels and assign it work; it delegates that work to subagents running your native agent CLIs and aims to deliver a reviewed draft pull request.

## Documentation

- [Architecture](docs/architecture.md)
- [Specs](docs/specs/) for identity, workers, and seed/tailnet setup
- [Operations guide](docs/operations.md): configuration reference, health, backup/restore, upgrades, alerts, residual risks
- [Development conventions](docs/development.md)

## Quickstart

You need a Hetzner project and API token, a Tailscale tailnet, a GitHub App installed on your repositories, optionally a Discord bot, and a subscription login for at least one supported agent CLI (for example Claude Code or Codex). Use dedicated provider accounts; see the [credential-mount risk](docs/operations.md#residual-credential-mount-risk).

1. **Seed a VPS.** Copy `deploy/examples/seed.yaml`, fill in your non-secret values, and name secrets by reference (`env`, `file`, or `prompt`; secret values are never accepted as flags).

   ```sh
   munibot seed plan --config seed.yaml          # read-only; prints a run ID and digest
   munibot seed apply <run-id> --digest <digest> # exact digest required
   munibot seed status <run-id>
   ```

   Review the plan before approving. If apply is interrupted, `munibot seed resume <run-id> --digest <digest>` continues. Nothing is exposed publicly: the daemon joins your tailnet and serves its console at `https://munibot.<tailnet>.ts.net`; use Tailscale SSH for maintenance.
2. **Enroll the owner.** Apply prints a one-time enrollment URL and code on your terminal (never in piped output; valid for 1 hour by default). Open the URL from a device on your tailnet and submit the code. This binds your Tailscale identity to the single owner account.
3. **Configure the instance.** On the host, edit `/etc/munibot/config.yaml` starting from [`example/munibot.yaml`](example/munibot.yaml) (reference: [operations guide](docs/operations.md#configuration-reference)): database and secret references, `github` App ID, installation ID and private key, `discord` token, `workers`, and `projects`. Restart with `sudo systemctl restart munibot`.
4. **Link Discord and GitHub.** In the console open **Identities**. For Discord, generate a code and send `/link <code>` to the bot in an allowed channel. For GitHub, start the device flow (requires `github.oauth_client_id`) and enter the shown code at GitHub. Only linked identities can assign work.
5. **Log in the provider CLIs.** In the console open the provider terminal for an account and run the CLI login in the browser terminal. Credentials stay in that account's isolated `home_dir` on the host.
6. **Attest providers and set routes.** In `workers`, pin each CLI `version`, add an `attestations` entry for every provider, version, account and transport you verified, and define `routes` per role (planner, implementer, reviewer, chat), optionally overridden per project under `routes.projects`. Only attested combinations are selectable.
7. **Add a project.** Add it under `projects` (or on the console **Settings** page): `name`, `repo: owner/name`, `base_branch`, `allowed_branches`, and an optional `policy`.
8. **Assign a first job.** Add the `munibot` label to an open issue in the project's repository (MuniBot polls every 60 seconds), or send `/work request:"..." project:<name>` in Discord. Follow progress on the console **Jobs** page or with `/status`.

MuniBot delivers **draft pull requests only** and never merges. Approval policy defaults to `none` (jobs run without approval). Set `policy.default` or a project's `policy` to `plan` (approve the plan first) or `plan_and_publish` (approve the plan and the publish step); approve from the console or with `/approve` and `/reject`. Cancel with `/cancel` or by removing the label.

## Build and test

Requires Go 1.27 (see `go.mod`).

```sh
make build   # writes bin/munibot
make test    # go test -race ./...
make vet     # go vet ./...
make lint    # gofmt check

go run ./cmd/munibot version
```

`make build` accepts `VERSION=`, `COMMIT=`, and `DATE=` overrides for release metadata.
