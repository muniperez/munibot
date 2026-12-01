## Worker sandbox image: git, Go and Node toolchains, and pinned provider CLIs.
## Build: docker build $(sed -n '/^[A-Z_]*=/s/^/--build-arg /p' versions.env) .
## No credentials are baked in; provide them at runtime.
ARG GO_VERSION=1.27.4
ARG NODE_VERSION=22

FROM golang:${GO_VERSION}-bookworm AS go

FROM node:${NODE_VERSION}-bookworm-slim

ARG CLAUDE_CODE_VERSION
ARG CODEX_VERSION
ARG COPILOT_CLI_VERSION
ARG GEMINI_CLI_VERSION

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl git gh make openssh-client ripgrep jq build-essential \
    && rm -rf /var/lib/apt/lists/*

COPY --from=go /usr/local/go /usr/local/go
ENV GOPATH=/home/worker/go \
    PATH=/usr/local/go/bin:/home/worker/go/bin:${PATH}

RUN test -n "${CLAUDE_CODE_VERSION}" && test -n "${CODEX_VERSION}" \
    && test -n "${COPILOT_CLI_VERSION}" && test -n "${GEMINI_CLI_VERSION}" \
    && npm install -g \
        "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
        "@openai/codex@${CODEX_VERSION}" \
        "@github/copilot@${COPILOT_CLI_VERSION}" \
        "@google/gemini-cli@${GEMINI_CLI_VERSION}" \
    && npm cache clean --force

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
