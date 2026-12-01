# MuniBot

MuniBot is an open-source, self-hosted, always-on semi-autonomous software engineer written in Go. You talk to it through chat channels and assign it work; it delegates that work to subagents running your native agent CLIs and aims to deliver a reviewed draft pull request.

## Documentation

- [Architecture](docs/architecture.md)
- [Specs](docs/specs/) for identity, workers, and seed/tailnet setup
- [Development conventions](docs/development.md)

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
