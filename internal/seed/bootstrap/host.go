package bootstrap

import (
	"context"
	"errors"
	"fmt"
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
				Summary: "Wait for cloud-init and install base packages (ca-certificates, curl, gnupg, ufw) on Debian or Ubuntu",
				Checks: []seed.Check{
					checkResult("bootstrap settings", errors.Join(errs...), true),
					checkResult("bootstrap access mode", modeErr, true),
				},
				Assumptions: []string{
					fmt.Sprintf("Initial SSH reaches the server's public address (output %q) on port 22 as %q with the provider-installed key; the provider stage itemizes that temporary inbound exception, and the firewall stage blocks it on the host once Tailscale SSH works.", cfg.AddressOutput, s.sshUser),
					"Cloud-init user-data contains no secrets; credentials are sent only over SSH stdin.",
				},
				Compensation: "None needed; package installation is idempotent and resume re-runs it.",
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, _, err := h.probe(ctx, Command{Name: "host_ready.check", Script: script(
				`. /etc/os-release`,
				`case "${ID:-}" in debian|ubuntu) ;; *) echo "unsupported host OS ${ID:-unknown}; Debian or Ubuntu is required" >&2; exit 4 ;; esac`,
				`test -f `+readyMarker+` || exit 3`,
				`for c in curl gpg ufw; do command -v "$c" >/dev/null 2>&1 || exit 3; done`,
			)})
			return ok, err
		},
		apply: func(ctx context.Context, h *host) error {
			_, err := h.exec(ctx, Command{Name: "host_ready.apply", Script: script(
				`if command -v cloud-init >/dev/null 2>&1; then cloud-init status --wait >/dev/null 2>&1 || true; fi`,
				`export DEBIAN_FRONTEND=noninteractive`,
				`apt-get update -q`,
				`apt-get install -y -q ca-certificates curl gnupg ufw`,
				`install -d -m 0755 /var/lib/munibot-seed`,
				`touch `+readyMarker,
			)})
			return err
		},
	}
}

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
				Summary: "Install Docker Engine from Docker's apt repository and enable it",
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
			_, err := h.exec(ctx, Command{Name: "docker.apply", Script: script(
				`export DEBIAN_FRONTEND=noninteractive`,
				`. /etc/os-release`,
				`install -m 0755 -d /etc/apt/keyrings`,
				`curl --fail --silent --show-error --location --proto '=https' "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc`,
				`chmod a+r /etc/apt/keyrings/docker.asc`,
				`echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/$ID $VERSION_CODENAME stable" > /etc/apt/sources.list.d/docker.list`,
				`apt-get update -q`,
				`apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin`,
				`systemctl enable --now docker`,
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

func munibotStage(cfg *Config) *stage {
	check := Command{Name: "munibot.check", Script: script(
		`if [ -x /usr/local/bin/munibot ]; then /usr/local/bin/munibot version; else exit 3; fi`,
		`test -f /etc/systemd/system/munibot.service || exit 3`,
		`systemctl is-enabled --quiet munibot || exit 3`,
		`test -f `+configPath+` || exit 3`,
		`id -nG munibot | tr ' ' '\n' | grep -qx docker || exit 3`,
	)}
	return &stage{
		cfg: cfg, name: StageMuniBot, phase: seed.StateConfiguring,
		plan: func(_ seed.Inputs, s settings, _ []error) seed.StagePlan {
			return seed.StagePlan{
				Summary: fmt.Sprintf("Install MuniBot %s with the release's deploy/install.sh (checksum-verified), add the munibot user to the docker group, and write %s if absent", s.release, configPath),
				Outputs: []string{OutputMuniBotVersion},
				Warnings: []string{
					"The munibot service user joins the docker group, which is root-equivalent on the host; worker sandboxes need it.",
					"An existing MuniBot installation at a different version is not upgraded; seed stops for operator action.",
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			ok, out, err := h.probe(ctx, check)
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
			url := fmt.Sprintf(installScriptURL, h.s.release)
			_, err := h.exec(ctx, Command{
				Name: "munibot.apply",
				Script: script(
					`umask 077`,
					`install -d -m 0700 /run/munibot-seed`,
					`curl --fail --silent --show-error --location --proto '=https' -o /run/munibot-seed/install.sh `+shellQuote(url),
					`sh /run/munibot-seed/install.sh `+shellQuote(h.s.release),
					`rm -f /run/munibot-seed/install.sh`,
					`usermod -aG docker munibot`,
					`install -d -o root -g munibot -m 0750 `+secretsDir,
					`if [ ! -e `+configPath+` ]; then`,
					`  cat > `+configPath+`.seed`,
					`  chown root:munibot `+configPath+`.seed`,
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
				`install -d -o root -g munibot -m 0750 `+secretsDir,
				`umask 077`,
				`printf '%s\n' 'postgres:///munibot?host=/var/run/postgresql' > `+databaseURLPath+`.seed`,
				`chown root:munibot `+databaseURLPath+`.seed`,
				`chmod 0640 `+databaseURLPath+`.seed`,
				`mv -f `+databaseURLPath+`.seed `+databaseURLPath,
			)})
			return err
		},
	}
}
