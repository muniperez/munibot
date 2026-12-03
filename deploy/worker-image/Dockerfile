## Worker sandbox image: git, Go and Node toolchains, and pinned provider CLIs.
## Build: docker build --build-arg GO_VERSION=<v> --build-arg NODE_VERSION=<v> . (see versions.env)
## No credentials are baked in; provide them at runtime.
ARG GO_VERSION=1.27.4
ARG NODE_VERSION=22

# golang:1.27.4-bookworm
FROM golang:${GO_VERSION}-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS go

# node:22-bookworm-slim
FROM node:${NODE_VERSION}-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl git gh make openssh-client ripgrep jq build-essential \
    && rm -rf /var/lib/apt/lists/*

COPY --from=go /usr/local/go /usr/local/go
ENV GOPATH=/home/worker/go \
    PATH=/usr/local/go/bin:/home/worker/go/bin:${PATH}

# Provider CLIs come from package-lock.json so transitive deps are locked.
# Versions in package.json must match versions.env (checked in CI).
COPY package.json package-lock.json /opt/worker-clis/
RUN cd /opt/worker-clis && npm ci --omit=dev && npm cache clean --force
ENV PATH=/opt/worker-clis/node_modules/.bin:${PATH}

# Copilot CLI extracts its bundled package, including native addons, into
# COPILOT_CACHE_HOME on first run. Sandboxes have a read-only root and noexec
# tmpfs homes, so extract it at build time into a read-only cache.
ENV COPILOT_CACHE_HOME=/opt/copilot-cache
RUN HOME=/tmp/copilot-build copilot --no-auto-update version \
    && rm -rf /tmp/copilot-build \
    && chmod -R a+rX /opt/copilot-cache

# Reuse the base image's uid 1000 "node" user under a clearer name.
RUN usermod -l worker -d /home/worker -m node \
    && groupmod -n worker node \
    && mkdir -p /workspace /home/worker/go \
    && chown -R worker:worker /workspace /home/worker

USER worker
WORKDIR /workspace
ENV HOME=/home/worker

LABEL org.opencontainers.image.source="https://github.com/muniperez/munibot" \
      org.opencontainers.image.title="munibot-worker"
