#!/bin/sh
set -eu

repo="muniperez/munibot"
releases_url="https://github.com/$repo/releases"

fail() {
  printf 'munibot installer: %s\n' "$*" >&2
  exit 1
}

need_command() {
  command -v "$1" >/dev/null 2>&1 || fail "required command not found: $1"
}

need_command uname
case "$(uname -s)" in
  Linux) ;;
  *) fail "installation is supported on Linux with systemd only" ;;
esac

need_command curl
need_command awk
need_command tar
need_command sha256sum
need_command install
need_command systemctl
need_command getent
need_command id

case "$(uname -m)" in
  x86_64 | amd64) arch="amd64" ;;
  aarch64 | arm64) arch="arm64" ;;
  *) fail "unsupported Linux architecture: $(uname -m)" ;;
esac

if [ "$#" -gt 1 ]; then
  fail "usage: $0 [version]"
fi

tag="${1:-latest}"
if [ "$tag" = "latest" ]; then
  latest_url=$(curl --fail --silent --show-error --location --output /dev/null --write-out '%{url_effective}' "$releases_url/latest") ||
    fail "could not resolve the latest GitHub release"
  case "$latest_url" in
    */releases/tag/v*) tag=${latest_url##*/} ;;
    *) fail "GitHub did not redirect to a versioned release" ;;
  esac
fi

case "$tag" in
  v[0-9]*) ;;
  *) fail "version must be a release tag such as v1.2.3" ;;
esac
case "$tag" in
  *[!A-Za-z0-9._+-]*) fail "invalid release tag: $tag" ;;
esac

if [ "$(id -u)" -ne 0 ]; then
  need_command sudo
fi

tag_version=${tag#v}
archive="munibot_${tag_version}_linux_${arch}.tar.gz"
release_url="$releases_url/download/$tag"

if [ "$(id -u)" -eq 0 ]; then
  cache_root="/var/cache/munibot/releases"
else
  cache_root="${XDG_CACHE_HOME:-${HOME:?HOME must be set}/.cache}/munibot/releases"
fi
case "$cache_root" in
  /*) ;;
  *) fail "cache directory must be an absolute path: $cache_root" ;;
esac
release_dir="$cache_root/$tag"
mkdir -p "$release_dir"
chmod 700 "$cache_root" "$release_dir"

# MUNIBOT_RELEASE_DIR names a directory that already holds the archive and
# checksums.txt that `munibot seed` already fetched or uploaded and verified,
# so the installer does not download them again. They are verified exactly
# like downloaded ones.
if [ -n "${MUNIBOT_RELEASE_DIR:-}" ]; then
  cp "$MUNIBOT_RELEASE_DIR/$archive" "$release_dir/$archive" ||
    fail "local release directory $MUNIBOT_RELEASE_DIR has no $archive"
  cp "$MUNIBOT_RELEASE_DIR/checksums.txt" "$release_dir/checksums.txt" ||
    fail "local release directory $MUNIBOT_RELEASE_DIR has no checksums.txt"
else
  curl --fail --silent --show-error --location "$release_url/$archive" --output "$release_dir/$archive" ||
    fail "could not download release archive $archive"
  curl --fail --silent --show-error --location "$release_url/checksums.txt" --output "$release_dir/checksums.txt" ||
    fail "could not download release checksums"
fi

checksum_line=$(awk -v name="$archive" '$2 == name { line = $0; count++ } END { if (count != 1) exit 1; print line }' "$release_dir/checksums.txt") ||
  fail "release checksums do not contain exactly one entry for $archive"
printf '%s\n' "$checksum_line" | (cd "$release_dir" && sha256sum --check --status -) ||
  fail "checksum verification failed for $archive"

tar -xzf "$release_dir/$archive" -C "$release_dir" munibot munibot.service ||
  fail "release archive is missing the binary or systemd unit"
test -f "$release_dir/munibot" || fail "release archive did not contain the munibot binary"
test -f "$release_dir/munibot.service" || fail "release archive did not contain the systemd unit"

run_root() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  else
    sudo "$@"
  fi
}

need_command groupadd
need_command useradd

if ! getent group munibot >/dev/null 2>&1; then
  run_root groupadd --system munibot
fi
if ! getent passwd munibot >/dev/null 2>&1; then
  run_root useradd --system --gid munibot --home-dir /var/lib/munibot --no-create-home --shell /usr/sbin/nologin munibot
fi

run_root install -d -o munibot -g munibot -m 0750 /etc/munibot
run_root install -d -o munibot -g munibot -m 0750 /var/lib/munibot
run_root install -o root -g root -m 0755 "$release_dir/munibot" /usr/local/bin/munibot
run_root install -o root -g root -m 0644 "$release_dir/munibot.service" /etc/systemd/system/munibot.service
run_root systemctl daemon-reload
run_root systemctl enable munibot.service

if run_root test -r /etc/munibot/config.yaml; then
  run_root systemctl restart munibot.service
  printf 'Installed and started MuniBot %s.\n' "$tag"
else
  printf 'Installed MuniBot %s and enabled its systemd unit.\n' "$tag"
  printf 'Create /etc/munibot/config.yaml, then run: sudo systemctl start munibot.service\n'
fi
