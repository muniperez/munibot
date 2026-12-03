package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/muniperez/munibot/internal/seed"
)

func hostReadyStage(cfg *Config) *stage {
	return &stage{
		cfg: cfg, name: StageHostReady, phase: seed.StateConfiguring,
		plan: func(in seed.Inputs, s settings, errs []error) seed.StagePlan {
			var modeErr error
			if in.Access.Mode != seed.AccessTailscale {
				modeErr = fmt.Errorf("host bootstrap supports access mode %q only, got %q", seed.AccessTailscale, in.Access.Mode)
			}
			return seed.StagePlan{
				Summary: "Wait for cloud-init and install base packages (ca-certificates, curl, gnupg, jq, ufw) on Debian or Ubuntu",
				Checks: []seed.Check{
					checkResult("bootstrap settings", errors.Join(errs...), true),
					checkResult("bootstrap access mode", modeErr, true),
				},
				Assumptions: []string{
					fmt.Sprintf("Initial SSH reaches the server's public address (output %q) on port 22 as %q with the provider-installed key; the provider stage itemizes that temporary inbound exception, and the firewall stage blocks it on the host once Tailscale SSH works.", cfg.AddressOutput, s.sshUser),
					"Cloud-init user-data contains no secrets; credentials are sent only over SSH stdin.",
				},
				Warnings: []string{
					fmt.Sprintf("Unless the provider stage records the server's SSH host keys from an authenticated channel (output %q), the first SSH connection trusts the host keys it is shown (TOFU). That connection sends no secrets; the keys are journaled and every later connection, including those that send credentials, must present the same keys.", cfg.HostKeysOutput),
				},
				Compensation: "None needed; package installation is idempotent and resume re-runs it.",
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, _, err := h.probe(ctx, Command{Name: "host_ready.check", Script: script(
				`. /etc/os-release`,
				`case "${ID:-}" in debian|ubuntu) ;; *) echo "unsupported host OS ${ID:-unknown}; Debian or Ubuntu is required" >&2; exit 4 ;; esac`,
				`test -f `+readyMarker+` || exit 3`,
				`for c in curl gpg jq ufw; do command -v "$c" >/dev/null 2>&1 || exit 3; done`,
			)})
			return ok, err
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "host_ready.apply", Script: script(
				`if command -v cloud-init >/dev/null 2>&1; then cloud-init status --wait >/dev/null 2>&1 || true; fi`,
				`export DEBIAN_FRONTEND=noninteractive`,
				`apt-get update -q`,
				`apt-get install -y -q ca-certificates curl gnupg jq ufw`,
				`install -d -m 0755 /var/lib/munibot-seed`,
				`touch `+readyMarker,
			)})
			return err
		},
	}
}

// dockerKeyFingerprint pins Docker's apt repository signing key
// (download.docker.com/linux/<distro>/gpg).
const dockerKeyFingerprint = "9DC858229FC7DD38854AE2D88D81803C0EBFCD88"

func dockerStage(cfg *Config) *stage {
	check := Command{Name: "docker.check", Script: script(
		`command -v docker >/dev/null 2>&1 || exit 3`,
		`systemctl is-active --quiet docker || exit 3`,
		`docker version --format '{{.Server.Version}}'`,
	)}
	return &stage{
		cfg: cfg, name: StageDocker, phase: seed.StateConfiguring,
		plan: func(seed.Inputs, settings, []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: "Install Docker Engine from Docker's apt repository, pinning its signing key fingerprint " + dockerKeyFingerprint + ", and enable it",
				Outputs: []string{OutputDockerVersion},
				Warnings: []string{
					"Docker Engine is installed at the repository's current stable version; the installed version is recorded as an output.",
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, check)
			if err != nil || !ok {
				return false, err
			}
			return true, h.sc.RecordOutput(ctx, OutputDockerVersion, strings.TrimSpace(out))
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "docker.apply", Script: script(slices.Concat(
				[]string{
					`export DEBIAN_FRONTEND=noninteractive`,
					`. /etc/os-release`,
				},
				pinnedAptRepo("docker", "https://download.docker.com/linux/$ID/gpg", dockerKeyFingerprint,
					"/etc/apt/keyrings/docker.asc", "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/$ID $VERSION_CODENAME stable"),
				[]string{
					`apt-get update -q`,
					`apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin`,
					`systemctl enable --now docker`,
				})...,
			)})
			return err
		},
	}
}

// configYAML is the initial daemon configuration. It holds only secret
// references; the files they name are written by later stages.
func configYAML(s settings) string {
	return fmt.Sprintf(`# Written by munibot seed. Secrets are file references, never values.
database:
  url:
    file: %s
tailscale:
  hostname: %s
  state_dir: %s
  auth_key:
    file: %s
policy:
  default: none
`, databaseURLPath, s.daemonNode, tsnetStateDir, daemonAuthKeyPath)
}

// releaseShell defines shell variables for the pinned release (tag, arch,
// archive, cache) and verify_release DIR, which checks DIR/checksums.txt
// against the plan digest and DIR/$archive against its single entry.
func releaseShell(s settings) string {
	return strings.Join([]string{
		`case "$(uname -m)" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported architecture $(uname -m)" >&2; exit 4 ;; esac`,
		`tag=` + shellQuote(s.release),
		`archive="munibot_${tag#v}_linux_${arch}.tar.gz"`,
		`cache=/var/cache/munibot/releases/$tag`,
		// fetch URL OUT exits 4 (operator action) on HTTP 404/410, which a
		// retry cannot repair. Every other failure exits 70, so curl's own
		// exit codes (4 is "feature not supported") never reach the reserved
		// operator or unsatisfied codes. -q ignores host curlrc files.
		`fetch() {`,
		`  code=$(curl -q --silent --show-error --location --proto '=https' -o "$2" -w '%{http_code}' "$1") || { echo "download of $1 failed (curl exit $?)" >&2; return 70; }`,
		`  case "$code" in`,
		`    2??) return 0 ;;`,
		`    404|410) echo "pinned artifact not found (HTTP $code): $1 (release $tag); restore or publish the same artifact and resume, or create a new plan for a different pin" >&2; exit 4 ;;`,
		`    *) echo "download of $1 failed with HTTP $code" >&2; return 70 ;;`,
		`  esac`,
		`}`,
		`verify_release() {`,
		`  echo ` + shellQuote(s.checksumsSHA+"  checksums.txt") + ` | (cd "$1" && sha256sum --check --status -) || { echo "checksums.txt in $1 does not match the approved digest" >&2; return 1; }`,
		`  line=$(awk -v name="$archive" '$2 == name { line = $0; n++ } END { if (n != 1) exit 1; print line }' "$1/checksums.txt") || { echo "checksums.txt has no single entry for $archive" >&2; return 1; }`,
		`  printf '%s\n' "$line" | (cd "$1" && sha256sum --check --status -) || { echo "$archive in $1 does not match checksums.txt" >&2; return 1; }`,
		`}`,
	}, "\n")
}

func munibotStage(cfg *Config) *stage {
	// The installed binary is compared with the verified release archive
	// before it is ever run, including by this check.
	checkCmd := func(s settings) Command {
		return Command{Name: "munibot.check", Script: script(
			`test -x /usr/local/bin/munibot || exit 3`,
			releaseShell(s),
			`if ! verify_release "$cache" 2>/dev/null || ! tar -xzOf "$cache/$archive" munibot | cmp -s - /usr/local/bin/munibot; then`,
			`  echo "/usr/local/bin/munibot is not the verified MuniBot $tag release binary; remove it or upgrade separately" >&2`,
			`  exit 4`,
			`fi`,
			`/usr/local/bin/munibot version`,
			`test -f /etc/systemd/system/munibot.service || exit 3`,
			`systemctl is-enabled --quiet munibot || exit 3`,
			`test -f `+configPath+` || exit 3`,
			`id -nG munibot | tr ' ' '\n' | grep -qx docker || exit 3`,
		)}
	}
	return &stage{
		cfg: cfg, name: StageMuniBot, phase: seed.StateConfiguring,
		plan: func(_ seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Install MuniBot %s with the release's deploy/install.sh, add the munibot user to the docker group, and write %s if absent. install.sh must match SHA-256 %s and the release archive must match checksums.txt with SHA-256 %s, before and after installation; nothing from the release runs until both match.", s.release, configPath, s.installerSHA, s.checksumsSHA),
				Outputs: []string{OutputMuniBotVersion},
				Warnings: []string{
					"The munibot service user joins the docker group, which is root-equivalent on the host; worker sandboxes need it.",
					"An existing MuniBot installation at a different version is not upgraded; seed stops for operator action.",
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, checkCmd(h.s))
			if err != nil {
				return false, err
			}
			installed := parseVersion(out)
			if installed != "" && installed != h.s.release && "v"+installed != h.s.release {
				return false, seed.NeedsOperator(fmt.Errorf("MuniBot %s is already installed but the plan pins %s; upgrade is a separate operation", installed, h.s.release))
			}
			if !ok {
				return false, nil
			}
			return true, h.sc.RecordOutput(ctx, OutputMuniBotVersion, installed)
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{
				Name: "munibot.apply",
				Script: script(
					`umask 077`,
					`dir=/run/munibot-seed/release`,
					`rm -rf "$dir"`,
					`install -d -m 0700 /run/munibot-seed "$dir"`,
					`trap 'rm -rf "$dir"; if [ -e `+configPath+`.seed-hold ]; then mv -f `+configPath+`.seed-hold `+configPath+`; fi' EXIT`,
					releaseShell(h.s),
					`release_url=`+shellQuote(fmt.Sprintf(releaseDownloadURL, h.s.release)),
					localFetchShell(h.s),
					`fetch `+shellQuote(fmt.Sprintf(installScriptURL, h.s.release))+` "$dir/install.sh"`,
					`echo `+shellQuote(h.s.installerSHA+"  install.sh")+` | (cd "$dir" && sha256sum --check --status -) || { echo "install.sh does not match the approved digest" >&2; exit 4; }`,
					`fetch "$release_url/checksums.txt" "$dir/checksums.txt"`,
					`fetch "$release_url/$archive" "$dir/$archive"`,
					`verify_release "$dir" || exit 4`,
					`tar -xzf "$dir/$archive" -C "$dir" munibot`,
					// install.sh restarts the service when a config exists; hold
					// it aside so nothing from the release runs before the
					// post-install check.
					`if [ -e `+configPath+` ]; then mv -f `+configPath+` `+configPath+`.seed-hold; fi`,
					// The installer downloads the assets again; its curl is a
					// shim that records a definitive not-found, which maps to
					// operator action like fetch does.
					`real_curl=$(command -v curl)`,
					`install -d -m 0700 "$dir/bin"`,
					`cat > "$dir/bin/curl" <<'SHIM'`,
					`#!/bin/sh`,
					// Record only the status and the requested URL; the effective
					// URL after a redirect may carry a signed query string.
					`out=$("$REAL_CURL" -q "$@" -w '%{http_code}') && exit 0`,
					`rc=$?`,
					`case "$out" in 404|410)`,
					`  for a in "$@"; do case "$a" in https://*) printf '%s %s\n' "$out" "${a%%\?*}" > "$SEED_NOTFOUND"; break ;; esac; done ;;`,
					`esac`,
					`exit $rc`,
					`SHIM`,
					`chmod 0700 "$dir/bin/curl"`,
					`PATH="$dir/bin:$PATH" REAL_CURL="$real_curl" SEED_NOTFOUND="$dir/notfound" sh "$dir/install.sh" "$tag" || {`,
					`  rc=$?`,
					`  if [ -s "$dir/notfound" ]; then`,
					`    echo "pinned artifact not found (HTTP $(cat "$dir/notfound")) (release $tag); restore or publish the same artifact and resume, or create a new plan for a different pin" >&2`,
					`    exit 4`,
					`  fi`,
					`  exit $rc`,
					`}`,
					`if ! verify_release "$cache" || ! cmp -s "$dir/munibot" /usr/local/bin/munibot; then`,
					`  systemctl disable --now munibot.service >/dev/null 2>&1 || true`,
					`  rm -f /usr/local/bin/munibot`,
					`  echo "installed MuniBot does not match the verified release archive; removed it" >&2`,
					`  exit 4`,
					`fi`,
					`if [ -e `+configPath+`.seed-hold ]; then mv -f `+configPath+`.seed-hold `+configPath+`; fi`,
					`usermod -aG docker munibot`,
					// The daemon replaces config and secret files by rename, which needs write access to their directories.
					`install -d -o munibot -g munibot -m 0750 `+configDir,
					`install -d -o munibot -g munibot -m 0700 `+secretsDir,
					`if [ ! -e `+configPath+` ]; then`,
					`  cat > `+configPath+`.seed`,
					`  chown munibot:munibot `+configPath+`.seed`,
					`  chmod 0640 `+configPath+`.seed`,
					`  mv -f `+configPath+`.seed `+configPath,
					`fi`,
				),
				Stdin: []byte(configYAML(h.s)),
			})
			return err
		},
	}
}

// parseVersion extracts the version from `munibot version` output.
func parseVersion(out string) string {
	for line := range strings.Lines(out) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "version:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func postgresStage(cfg *Config) *stage {
	const psql = `runuser -u postgres -- psql -XtAc`
	hasRole := psql + ` "SELECT 1 FROM pg_roles WHERE rolname = 'munibot'" | grep -qx 1`
	hasDB := psql + ` "SELECT 1 FROM pg_database WHERE datname = 'munibot'" | grep -qx 1`
	check := Command{Name: "postgres.check", Script: script(
		`cd /`,
		`command -v psql >/dev/null 2>&1 || exit 3`,
		`systemctl is-active --quiet postgresql || exit 3`,
		hasRole+` || exit 3`,
		hasDB+` || exit 3`,
		`test -s `+databaseURLPath+` || exit 3`,
		psql+` 'SHOW server_version'`,
	)}
	return &stage{
		cfg: cfg, name: StagePostgres, phase: seed.StateConfiguring,
		plan: func(seed.Inputs, settings, []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: "Install PostgreSQL from the distribution and create the munibot role and database with local peer authentication (no password, no network listener)",
				Outputs: []string{OutputPostgresVersion},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, check)
			if err != nil || !ok {
				return false, err
			}
			return true, h.sc.RecordOutput(ctx, OutputPostgresVersion, strings.TrimSpace(out))
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "postgres.apply", Script: script(
				`cd /`,
				`export DEBIAN_FRONTEND=noninteractive`,
				`apt-get install -y -q postgresql`,
				`systemctl enable --now postgresql`,
				hasRole+` || runuser -u postgres -- createuser --no-superuser --no-createdb --no-createrole munibot`,
				hasDB+` || runuser -u postgres -- createdb --owner=munibot munibot`,
				`install -d -o munibot -g munibot -m 0700 `+secretsDir,
				`umask 077`,
				`printf '%s\n' 'postgres:///munibot?host=/var/run/postgresql' > `+databaseURLPath+`.seed`,
				`chown munibot:munibot `+databaseURLPath+`.seed`,
				`chmod 0600 `+databaseURLPath+`.seed`,
				`mv -f `+databaseURLPath+`.seed `+databaseURLPath,
			)})
			return err
		},
	}
}
