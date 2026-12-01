# Worker sandbox image

Non-root (`worker`) image with git, Go, Node and pinned provider CLIs. No
credentials are baked in.

- `versions.env`: pinned toolchain and CLI versions.
- `package.json` / `package-lock.json`: provider CLIs, installed with `npm ci`.
  Update both and `versions.env` together.
- Base images are pinned by digest in the `Dockerfile`.
- `smoke.sh <image>`: runs each CLI `--version` as the non-root user and
  asserts the pins.

Build: `docker build --build-arg GO_VERSION=... --build-arg NODE_VERSION=... .`

## Deferred providers

Grok Build (`grok`) and Muse Code (`muse`) are not installed. xAI documents
`curl | bash` and an npm package, but no pinned, checksum-verifiable release
was verified from an official source, and Muse Code has no verified install
method. Both stay deferred until a pinned release with a published checksum is
verified (see `docs/specs/workers.md`). Installing from unverified sources is
not allowed.

Wiring these pins into MuniBot worker config is not implemented here; it is
tracked separately.
