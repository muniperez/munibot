#!/usr/bin/env bash
# Usage: smoke.sh <image>. Asserts non-root user and pinned CLI versions.
set -euo pipefail
image=${1:?image required}
dir=$(cd "$(dirname "$0")" && pwd)
# shellcheck disable=SC1091
source "$dir/versions.env"

run() { docker run --rm "$image" "$@"; }

[ "$(run id -u)" != 0 ] || { echo "image runs as root" >&2; exit 1; }

check() { # name expected command...
  local name=$1 want=$2 out
  shift 2
  out=$(run "$@" 2>&1)
  grep -qF "$want" <<<"$out" || { echo "$name: want $want, got: $out" >&2; exit 1; }
  echo "ok $name $want"
}

check go "go$GO_VERSION" go version
check claude "$CLAUDE_CODE_VERSION" claude --version
check codex "$CODEX_VERSION" codex --version
check copilot "$COPILOT_CLI_VERSION" copilot --version
check gemini "$GEMINI_CLI_VERSION" gemini --version
