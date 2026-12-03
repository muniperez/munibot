#!/bin/sh
set -eu

repo_root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
dist_dir=${1:-"$repo_root/dist"}
archive_path=$(find "$dist_dir" -maxdepth 1 -type f -name 'munibot_*_linux_amd64.tar.gz' | head -n 1)
test -n "$archive_path" && test -f "$archive_path" || {
  printf 'no linux amd64 GoReleaser archive found in %s\n' "$dist_dir" >&2
  exit 1
}

archive=${archive_path##*/}
version=${archive#munibot_}
version=${version%_linux_amd64.tar.gz}
tag="v$version"
work_dir="$repo_root/.local/artifacts/24-install-test"
rm -rf "$work_dir"
mkdir -p "$work_dir/good" "$work_dir/bad" "$work_dir/bin"
cp "$archive_path" "$work_dir/good/$archive"
cp "$archive_path" "$work_dir/bad/$archive"
cp "$dist_dir/checksums.txt" "$work_dir/good/checksums.txt"
cp "$dist_dir/checksums.txt" "$work_dir/bad/checksums.txt"

python3 - "$work_dir/bad/checksums.txt" "$archive" <<'PY'
from pathlib import Path
import sys

checksum_file = Path(sys.argv[1])
archive = sys.argv[2]
lines = checksum_file.read_text().splitlines()
for index, line in enumerate(lines):
    fields = line.split(maxsplit=1)
    if len(fields) == 2 and fields[1] == archive:
        lines[index] = "0" * 64 + "  " + archive
        break
else:
    raise SystemExit(f"checksum entry not found for {archive}")
checksum_file.write_text("\n".join(lines) + "\n")
PY

real_curl=$(command -v curl)
export INSTALL_TEST_REAL_CURL="$real_curl"

cat >"$work_dir/bin/curl" <<'PY'
#!/usr/bin/env python3
import os
import sys

prefix = "https://github.com/muniperez/munibot/releases"
base = os.environ["INSTALL_TEST_BASE_URL"]
args = [base + arg[len(prefix):] if arg.startswith(prefix) else arg for arg in sys.argv[1:]]
os.execv(os.environ["INSTALL_TEST_REAL_CURL"], ["curl", *args])
PY

cat >"$work_dir/bin/sudo" <<'SH'
#!/bin/sh
exec "$@"
SH

cat >"$work_dir/bin/systemctl" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >>"$INSTALL_TEST_SANDBOX/systemctl.log"
SH

cat >"$work_dir/bin/install" <<'SH'
#!/bin/sh
printf '%s\n' "$*" >>"$INSTALL_TEST_SANDBOX/install.log"
SH

for command in getent groupadd useradd; do
  cat >"$work_dir/bin/$command" <<'SH'
#!/bin/sh
exit 0
SH
done
chmod +x "$work_dir"/bin/*

port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')
cat >"$work_dir/server.py" <<'PY'
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import sys

root = Path(sys.argv[1])
tag = sys.argv[2]
port = int(sys.argv[3])

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            return

        parts = self.path.strip("/").split("/")
        if len(parts) == 3 and parts[1:] == ["releases", "latest"] and parts[0] in ("good", "bad"):
            self.send_response(302)
            self.send_header("Location", f"/{parts[0]}/releases/tag/{tag}")
            self.end_headers()
            return

        if len(parts) == 4 and parts[1:] == ["releases", "tag", tag] and parts[0] in ("good", "bad"):
            self.send_response(200)
            self.end_headers()
            return

        if len(parts) == 5 and parts[1:4] == ["releases", "download", tag] and parts[0] in ("good", "bad"):
            asset = Path(parts[4]).name
            file_path = root / parts[0] / asset
            if file_path.is_file():
                body = file_path.read_bytes()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return

        self.send_error(404)

    def log_message(self, *_):
        print(self.path, file=sys.stderr)

HTTPServer(("127.0.0.1", port), Handler).serve_forever()
PY

python3 "$work_dir/server.py" "$work_dir" "$tag" "$port" >"$work_dir/server.log" 2>&1 &
server_pid=$!
cleanup() {
  kill "$server_pid" 2>/dev/null || true
  wait "$server_pid" 2>/dev/null || true
  rm -rf "$work_dir"
}
trap cleanup EXIT HUP INT TERM

server_url="http://127.0.0.1:$port"
ready=false
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if "$real_curl" --fail --silent "$server_url/health" >/dev/null; then
    ready=true
    break
  fi
  sleep 1
done
test "$ready" = true || {
  cat "$work_dir/server.log" >&2
  printf 'local release fixture server did not start\n' >&2
  exit 1
}

export PATH="$work_dir/bin:$PATH"
export INSTALL_TEST_SANDBOX="$work_dir/good-sandbox"
export INSTALL_TEST_BASE_URL="$server_url/good/releases"
export XDG_CACHE_HOME="$work_dir/good-cache"
mkdir -p "$INSTALL_TEST_SANDBOX"
"$repo_root/deploy/install.sh" >"$work_dir/good.log" 2>&1 || {
  cat "$work_dir/good.log" >&2
  cat "$work_dir/server.log" >&2
  exit 1
}
grep -F '/usr/local/bin/munibot' "$INSTALL_TEST_SANDBOX/install.log" >/dev/null
grep -F '/etc/systemd/system/munibot.service' "$INSTALL_TEST_SANDBOX/install.log" >/dev/null

# A staged release directory is installed without downloading anything.
export INSTALL_TEST_SANDBOX="$work_dir/local-sandbox"
export INSTALL_TEST_BASE_URL="$server_url/missing/releases"
export XDG_CACHE_HOME="$work_dir/local-cache"
mkdir -p "$INSTALL_TEST_SANDBOX"
MUNIBOT_RELEASE_DIR="$work_dir/good" "$repo_root/deploy/install.sh" "$tag" >"$work_dir/local.log" 2>&1 || {
  cat "$work_dir/local.log" >&2
  exit 1
}
grep -F '/usr/local/bin/munibot' "$INSTALL_TEST_SANDBOX/install.log" >/dev/null

export INSTALL_TEST_SANDBOX="$work_dir/bad-sandbox"
export INSTALL_TEST_BASE_URL="$server_url/bad/releases"
export XDG_CACHE_HOME="$work_dir/bad-cache"
mkdir -p "$INSTALL_TEST_SANDBOX"
if "$repo_root/deploy/install.sh" >"$work_dir/bad.log" 2>&1; then
  printf 'installer unexpectedly accepted a bad checksum\n' >&2
  exit 1
fi
grep -F 'checksum verification failed' "$work_dir/bad.log" >/dev/null
test ! -f "$INSTALL_TEST_SANDBOX/install.log"

printf 'installer accepted a valid checksum and a staged release directory, and rejected an invalid checksum\n'
