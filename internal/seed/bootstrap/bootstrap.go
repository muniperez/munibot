// Package bootstrap implements the host stages of `munibot seed`: it turns a
// freshly provisioned server into a running MuniBot that is reachable only
// over the operator's tailnet, then issues the single-use owner enrollment
// code. See docs/specs/seed.md "Provisioning boundaries and stages",
// "Private access and maintenance", and "Explicit network exposure".
//
// Every stage implements [seed.Stage] and talks to the host only through a
// [Runner], normally [OpenSSH]. Stages run in this order:
//
//	configuring:      host_ready → release → docker → munibot → egress_proxy → postgres
//	joining_tailnet:  tailscale_host → daemon_tailnet → firewall
//	enrolling_owner:  owner_enrollment
//	verifying:        verify
//
// The first stages reach the host on the public address a provider stage
// recorded (by default the "server.ipv4" output). Once the host's tailnet
// address is recorded, every stage, including earlier stages rechecked on
// resume, connects over the tailnet, so the private maintenance path is
// proven before the host firewall drops public inbound traffic.
//
// Every SSH connection is pinned to host keys recorded in the run journal.
// When a provider stage records the server's keys from an authenticated
// channel (output "server.ssh_host_keys"), they are used. Otherwise the keys
// are trusted on first use: they are scanned once by host_ready, which sends
// no secrets, and every later connection must prove the same keys. The
// tailnet endpoint's keys are read from the host over that pinned channel.
//
// Secrets never appear in cloud-init, scripts, or process arguments. Tailscale
// auth keys are resolved from the approved plan's secret references and sent
// to the host on SSH stdin. The plaintext enrollment code is handed only to
// [Config.DeliverEnrollment]; the host receives its SHA-256 hash.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

// Stage names. They key journal records and must stay stable.
const (
	StageHostReady       = "bootstrap.host_ready"
	StageRelease         = "bootstrap.release"
	StageDocker          = "bootstrap.docker"
	StageMuniBot         = "bootstrap.munibot"
	StageEgressProxy     = "bootstrap.egress_proxy"
	StagePostgres        = "bootstrap.postgres"
	StageTailscaleHost   = "bootstrap.tailscale_host"
	StageDaemonTailnet   = "bootstrap.daemon_tailnet"
	StageFirewall        = "bootstrap.firewall"
	StageOwnerEnrollment = "bootstrap.owner_enrollment"
	StageVerify          = "bootstrap.verify"
)

// Secret purposes the plan must declare in [seed.Inputs.Secrets]. Use
// single-use, pre-authorized keys; the two nodes need separate keys.
const (
	SecretHostAuthKey   = "tailscale_host_auth_key"
	SecretDaemonAuthKey = "tailscale_daemon_auth_key"
)

// Keys read from [seed.Inputs.Settings]. They are effect-bearing and part of
// the plan digest.
const (
	// SettingReleaseVersion is the pinned MuniBot release tag, such as
	// "v1.2.3". Required.
	SettingReleaseVersion = "release_version"
	// SettingSSHUser is the bootstrap login. Defaults to "root".
	SettingSSHUser = "ssh_user"
	// SettingHostNodeName is the host's own tailnet node name used for
	// Tailscale SSH maintenance. Defaults to "<access.node_name>-host".
	SettingHostNodeName = "tailscale_host_name"
	// SettingEnrollmentTTL is how long the owner enrollment code is valid,
	// as a Go duration. Defaults to 1h; at most 24h.
	SettingEnrollmentTTL = "enrollment_ttl"
	// SettingInstallerSHA256 is the hex SHA-256 of the pinned release's
	// deploy/install.sh. Required; the script is not run unless it matches.
	SettingInstallerSHA256 = "release_installer_sha256"
	// SettingChecksumsSHA256 is the hex SHA-256 of the pinned release's
	// checksums.txt asset. Required; the release archive must match an
	// entry in a checksums file with this digest. In local artifact mode it
	// is the digest of the checksums file seed generates for the archive.
	SettingChecksumsSHA256 = "release_checksums_sha256"
	// SettingReleaseSource selects where release artifacts come from:
	// ReleaseSourcePublished (default) or ReleaseSourceLocal.
	SettingReleaseSource = "release_source"
	// SettingLocalArchive is the absolute path of a locally built linux
	// release archive in the GoReleaser layout
	// (munibot_<version>_linux_<arch>.tar.gz). Local artifact mode only.
	SettingLocalArchive = "release_local_archive"
	// SettingLocalInstaller is the absolute path of the deploy/install.sh
	// to run. Local artifact mode only.
	SettingLocalInstaller = "release_local_installer"
	// SettingArchiveSHA256 is the hex SHA-256 of the local archive. Local
	// artifact mode only.
	SettingArchiveSHA256 = "release_archive_sha256"
	// SettingServerArch is the linux architecture of the selected server
	// type, amd64 or arm64. Required; the release must include the archive
	// for it.
	SettingServerArch = "server_arch"
)

// Release sources. See [SettingReleaseSource].
const (
	// ReleaseSourcePublished downloads the pinned release from GitHub. Plan
	// and apply verify that it is published before any provider mutation.
	ReleaseSourcePublished = "published"
	// ReleaseSourceLocal uploads a locally built archive and installer over
	// the bootstrap SSH channel, for pre-release validation. Use
	// [LocalReleaseSettings] to fill in the settings.
	ReleaseSourceLocal = "local"
)

// OwnerMethodEnrollmentCode is the [seed.Owner] method this package
// implements: a short-lived, single-use code redeemed in the private console
// by a Tailscale-authenticated human. [seed.Owner.Identity] must name that
// human as a numeric Tailscale user ID or a Tailscale login name; it is
// resolved to the stable user ID the code is bound to.
const OwnerMethodEnrollmentCode = "enrollment_code"

// Outputs recorded by the stages.
const (
	OutputDockerVersion   = "host.docker_version"
	OutputMuniBotVersion  = "host.munibot_version"
	OutputPostgresVersion = "host.postgres_version"
	// OutputEgressProxyImage is the release archive digest the egress proxy
	// image was built from.
	OutputEgressProxyImage = "host.egress_proxy_image"
	OutputHostSSHKeys      = "host.ssh_host_keys"
	OutputHostTailnetIP    = "tailscale.host_ipv4"
	OutputTailnetSSHKeys   = "tailscale.ssh_host_keys"
	OutputHostDNSName      = "tailscale.host_dns_name"
	OutputDaemonDNSName    = "tailscale.daemon_dns_name"
	OutputDaemonNodeID     = "tailscale.daemon_node_id"
	OutputOwnerUserID      = "enrollment.owner_tailscale_user_id"
	OutputEnrollmentURL    = "enrollment.url"
	OutputEnrollExpiresAt  = "enrollment.expires_at"
	OutputConsoleURL       = "console.url"
)

// DefaultAddressOutput is the output key a provider stage records with the
// server's public IPv4 address.
const DefaultAddressOutput = "server.ipv4"

// DefaultHostKeysOutput is the output key a provider stage may record with
// the server's SSH host public keys, one "<type> <base64>" per line, when it
// learned them over an authenticated channel. When absent, keys are trusted
// on first use.
const DefaultHostKeysOutput = "server.ssh_host_keys"

// DefaultHealthPath is the private console path the verify stage requests
// over HTTPS. The daemon must answer it with 200 once it is serving.
const DefaultHealthPath = "/healthz"

// Host paths shared with the release packaging (deploy/install.sh and
// deploy/systemd/munibot.service) and the daemon.
const (
	configDir         = "/etc/munibot"
	configPath        = configDir + "/config.yaml"
	secretsDir        = configDir + "/secrets"
	databaseURLPath   = secretsDir + "/database-url"
	daemonAuthKeyPath = secretsDir + "/tailscale-auth-key"
	tsnetStateDir     = "/var/lib/munibot/tsnet"
	// EnrollmentDir holds the pending owner enrollment record. See
	// [EnrollmentRecord].
	EnrollmentDir = "/var/lib/munibot/enrollment"
	// EnrollmentPendingFile is written by seed and holds only the code hash.
	EnrollmentPendingFile = EnrollmentDir + "/owner.json"
	// EnrollmentConsumedFile is where the daemon atomically renames the
	// pending record after it binds the owner.
	EnrollmentConsumedFile = EnrollmentDir + "/owner.consumed.json"
	readyMarker            = "/var/lib/munibot-seed/cloud-init.done"
	installScriptURL       = "https://raw.githubusercontent.com/muniperez/munibot/%s/deploy/install.sh"
	releaseDownloadURL     = "https://github.com/muniperez/munibot/releases/download/%s"
)

// Enrollment is handed to [Config.DeliverEnrollment] so the local CLI can
// show the code to the operator once. Code must never be logged or
// journaled.
type Enrollment struct {
	Code      seed.Secret
	URL       string
	ExpiresAt time.Time
}

// Config configures the bootstrap stages. Effect-bearing choices come from
// the plan inputs, not from Config.
type Config struct {
	// Runner executes remote commands. Required.
	Runner Runner
	// DeliverEnrollment shows a newly issued owner enrollment code to the
	// operator. It is called before the code's hash is written to the host,
	// so the most recently delivered code is the valid one. Required.
	DeliverEnrollment func(ctx context.Context, e Enrollment) error
	// ProbeConsole checks from the operator's machine that the private
	// console answers over the tailnet. It receives the console base URL
	// ("https://<approved hostname>"). Defaults to an HTTPS GET of
	// HealthPath with standard certificate verification that requires 200.
	ProbeConsole func(ctx context.Context, url string) error
	// HTTPClient is used by the default console probe. Defaults to a client
	// with a 15s timeout and system roots.
	HTTPClient *http.Client
	// ReleaseHTTPClient checks that a published release is available while
	// planning and before apply. Defaults to a client with a 30s timeout
	// that follows redirects.
	ReleaseHTTPClient *http.Client
	// HealthPath defaults to DefaultHealthPath.
	HealthPath string
	// AddressOutput is the output key holding the server's public address.
	// Defaults to DefaultAddressOutput.
	AddressOutput string
	// HostKeysOutput is the output key holding provider-supplied SSH host
	// keys. Defaults to DefaultHostKeysOutput.
	HostKeysOutput string
	// Now defaults to time.Now.
	Now func() time.Time
	// Sleep waits between polls. Defaults to a context-aware timer.
	Sleep func(ctx context.Context, d time.Duration) error
	// PollInterval defaults to 5s.
	PollInterval time.Duration
	// JoinTimeout bounds waiting for the daemon to join the tailnet.
	// Defaults to 3m.
	JoinTimeout time.Duration
	// VerifyTimeout bounds waiting for final readiness. Defaults to 2m.
	VerifyTimeout time.Duration
	// Logger defaults to the stage logger.
	Logger *slog.Logger
}

// Stages returns the bootstrap stages in execution order. Register them
// after the provider stages that create the server.
func Stages(cfg Config) ([]seed.Stage, error) {
	if cfg.Runner == nil {
		return nil, errors.New("bootstrap: runner is required")
	}
	if cfg.DeliverEnrollment == nil {
		return nil, errors.New("bootstrap: enrollment delivery is required")
	}
	if cfg.AddressOutput == "" {
		cfg.AddressOutput = DefaultAddressOutput
	}
	if cfg.HostKeysOutput == "" {
		cfg.HostKeysOutput = DefaultHostKeysOutput
	}
	if cfg.HealthPath == "" {
		cfg.HealthPath = DefaultHealthPath
	}
	if !strings.HasPrefix(cfg.HealthPath, "/") {
		return nil, errors.New("bootstrap: health path must start with /")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.ReleaseHTTPClient == nil {
		cfg.ReleaseHTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.ProbeConsole == nil {
		cfg.ProbeConsole = httpsProbe(cfg.HTTPClient, cfg.HealthPath)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	if cfg.JoinTimeout <= 0 {
		cfg.JoinTimeout = 3 * time.Minute
	}
	if cfg.VerifyTimeout <= 0 {
		cfg.VerifyTimeout = 2 * time.Minute
	}
	c := &cfg
	return []seed.Stage{
		hostReadyStage(c),
		releaseStage(c),
		dockerStage(c),
		munibotStage(c),
		egressProxyStage(c),
		postgresStage(c),
		tailscaleHostStage(c),
		daemonTailnetStage(c),
		firewallStage(c),
		enrollmentStage(c),
		verifyStage(c),
	}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

var (
	releasePattern  = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$`)
	nodeNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	userPattern     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	sha256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	userIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	loginPattern    = regexp.MustCompile(`^[^\s@]+@[^\s@]+$`)
)

// settings are the validated, effect-bearing bootstrap selections of a plan.
type settings struct {
	release    string
	sshUser    string
	daemonNode string
	hostNode   string
	// hostname is the approved console host name, the daemon node's
	// MagicDNS name.
	hostname      string
	enrollmentTTL time.Duration
	installerSHA  string
	checksumsSHA  string
	// source is ReleaseSourcePublished or ReleaseSourceLocal. The local
	// fields are set only in local artifact mode.
	source         string
	localArchive   string
	localInstaller string
	archiveSHA     string
	archiveName    string
	localArch      string
	// serverArch is the selected server type's architecture.
	serverArch string
}

func parseSettings(in seed.Inputs) (settings, []error) {
	var errs []error
	s := settings{
		release:      in.Settings[SettingReleaseVersion],
		sshUser:      in.Settings[SettingSSHUser],
		daemonNode:   in.Access.NodeName,
		hostNode:     in.Settings[SettingHostNodeName],
		hostname:     strings.TrimSuffix(strings.ToLower(in.Access.Hostname), "."),
		installerSHA: in.Settings[SettingInstallerSHA256],
		checksumsSHA: in.Settings[SettingChecksumsSHA256],
		source:       in.Settings[SettingReleaseSource],
		serverArch:   in.Settings[SettingServerArch],
	}
	if !releasePattern.MatchString(s.release) {
		errs = append(errs, fmt.Errorf("settings.%s must be a pinned release tag such as v1.2.3, got %q", SettingReleaseVersion, s.release))
	}
	if s.sshUser == "" {
		s.sshUser = "root"
	}
	if !userPattern.MatchString(s.sshUser) {
		errs = append(errs, fmt.Errorf("settings.%s %q is not a valid user name", SettingSSHUser, s.sshUser))
	}
	if !nodeNamePattern.MatchString(s.daemonNode) {
		errs = append(errs, fmt.Errorf("access.node_name %q is not a valid tailnet node name", s.daemonNode))
	}
	if !hostnamePattern.MatchString(s.hostname) || !strings.HasPrefix(s.hostname, s.daemonNode+".") {
		errs = append(errs, fmt.Errorf("access.hostname %q must be the daemon node's MagicDNS name, %q followed by the tailnet domain", in.Access.Hostname, s.daemonNode+"."))
	}
	if !sha256Pattern.MatchString(s.installerSHA) {
		errs = append(errs, fmt.Errorf("settings.%s must be the 64-character lowercase hex SHA-256 of the release's deploy/install.sh", SettingInstallerSHA256))
	}
	if !sha256Pattern.MatchString(s.checksumsSHA) {
		errs = append(errs, fmt.Errorf("settings.%s must be the 64-character lowercase hex SHA-256 of the release's checksums.txt", SettingChecksumsSHA256))
	}
	errs = append(errs, parseReleaseSource(in, &s)...)
	if s.hostNode == "" {
		s.hostNode = s.daemonNode + "-host"
	}
	if !nodeNamePattern.MatchString(s.hostNode) || s.hostNode == s.daemonNode {
		errs = append(errs, fmt.Errorf("settings.%s %q must be a valid tailnet node name distinct from the daemon node", SettingHostNodeName, s.hostNode))
	}
	s.enrollmentTTL = time.Hour
	if v := in.Settings[SettingEnrollmentTTL]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 5*time.Minute || d > 24*time.Hour {
			errs = append(errs, fmt.Errorf("settings.%s %q must be a duration between 5m and 24h", SettingEnrollmentTTL, v))
		} else {
			s.enrollmentTTL = d
		}
	}
	return s, errs
}
