// Package bootstrap implements the host stages of `munibot seed`: it turns a
// freshly provisioned server into a running MuniBot that is reachable only
// over the operator's tailnet, then issues the single-use owner enrollment
// code. See docs/specs/seed.md "Provisioning boundaries and stages",
// "Private access and maintenance", and "Explicit network exposure".
//
// Every stage implements [seed.Stage] and talks to the host only through a
// [Runner], normally [OpenSSH]. Stages run in this order:
//
//	configuring:      host_ready → docker → munibot → postgres
//	joining_tailnet:  tailscale_host → daemon_tailnet → firewall
//	enrolling_owner:  owner_enrollment
//	verifying:        verify
//
// The first stages reach the host on the public address a provider stage
// recorded (by default the "server.ipv4" output). Once the host has joined
// the tailnet, every later stage connects over its tailnet address, so the
// private maintenance path is proven before the host firewall drops public
// inbound traffic.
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
	"regexp"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

// Stage names. They key journal records and must stay stable.
const (
	StageHostReady       = "bootstrap.host_ready"
	StageDocker          = "bootstrap.docker"
	StageMuniBot         = "bootstrap.munibot"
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
)

// OwnerMethodEnrollmentCode is the [seed.Owner] method this package
// implements: a short-lived, single-use code redeemed in the private console
// by a Tailscale-authenticated human.
const OwnerMethodEnrollmentCode = "enrollment_code"

// Outputs recorded by the stages.
const (
	OutputDockerVersion   = "host.docker_version"
	OutputMuniBotVersion  = "host.munibot_version"
	OutputPostgresVersion = "host.postgres_version"
	OutputHostTailnetIP   = "tailscale.host_ipv4"
	OutputHostDNSName     = "tailscale.host_dns_name"
	OutputDaemonDNSName   = "tailscale.daemon_dns_name"
	OutputEnrollmentURL   = "enrollment.url"
	OutputEnrollExpiresAt = "enrollment.expires_at"
	OutputConsoleURL      = "console.url"
)

// DefaultAddressOutput is the output key a provider stage records with the
// server's public IPv4 address.
const DefaultAddressOutput = "server.ipv4"

// Host paths shared with the release packaging (deploy/install.sh and
// deploy/systemd/munibot.service) and the daemon.
const (
	configPath        = "/etc/munibot/config.yaml"
	secretsDir        = "/etc/munibot/secrets"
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
	// ProbeConsole optionally checks from the operator's machine that the
	// private console URL answers over the tailnet. When nil, verify reports
	// that private HTTPS reachability must be checked by the operator.
	ProbeConsole func(ctx context.Context, url string) error
	// AddressOutput is the output key holding the server's public address.
	// Defaults to DefaultAddressOutput.
	AddressOutput string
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
		dockerStage(c),
		munibotStage(c),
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
)

// settings are the validated, effect-bearing bootstrap selections of a plan.
type settings struct {
	release       string
	sshUser       string
	daemonNode    string
	hostNode      string
	enrollmentTTL time.Duration
}

func parseSettings(in seed.Inputs) (settings, []error) {
	var errs []error
	s := settings{
		release:    in.Settings[SettingReleaseVersion],
		sshUser:    in.Settings[SettingSSHUser],
		daemonNode: in.Access.NodeName,
		hostNode:   in.Settings[SettingHostNodeName],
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
