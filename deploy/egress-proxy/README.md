# Sandbox egress proxy

`egress-proxy` is the allowlisting HTTP(S) forward proxy that MuniBot runs as
the only route out of a worker sandbox's internal Docker network. It's a thin
wrapper around [`internal/sandbox/egress`](../../internal/sandbox/egress),
which is built on [`elazarl/goproxy`](https://github.com/elazarl/goproxy).

Build the image on the Docker host from the repository root:

```sh
docker build -f deploy/egress-proxy/Dockerfile -t munibot-egress-proxy:local .
```

You don't run it yourself. MuniBot creates, configures, and replaces the
`munibot-<instance>-egress-proxy` container from `sandbox.egress`. See
[Sandbox egress](../../docs/operations.md#sandbox-egress).

Flags: `--listen` (default `:3128`), `--allow` (a comma-separated allowlist),
and `--allow-private` (tests only).
