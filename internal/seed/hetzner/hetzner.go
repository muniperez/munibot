// Package hetzner implements the Hetzner Cloud provider adapter for
// `munibot seed` as a set of [seed.Stage] values: an SSH key, a firewall, and
// the server.
//
// Every resource is looked up by its planned name and must carry the
// instance label before the adapter treats it as its own; a same-named
// resource without it is reported as an operator-action conflict and never
// adopted, replaced, or deleted. The run label records which run created a
// resource so journal records can distinguish created from reused resources.
// User-data is sent only when the caller supplies it in [Config.UserData], and
// must be secret-free: host configuration and credentials never travel
// through the provider bootstrap channel. Host bootstrap that needs SSH can
// open a temporary rule with [SettingBootstrapSSH] and remove it afterwards
// with [CloseBootstrapSSH].
//
// The API token is resolved from the plan's declared secret reference with
// [seed.StageContext.Secret] and is never logged or journaled.
package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"

	"github.com/muniperez/munibot/internal/seed"
)

// ProviderName is the value expected in seed.ProviderTarget.Name.
const ProviderName = "hetzner"

// TokenPurpose is the default secret purpose holding the Hetzner API token.
const TokenPurpose = "hetzner_api_token"

// Setting keys read from seed.Inputs.Settings.
const (
	SettingServerType   = "server_type"
	SettingImage        = "image"
	SettingServerName   = "server_name"
	SettingSSHPublicKey = "ssh_public_key"
	// SettingBootstrapSSH ("true") opens inbound tcp/22 for host bootstrap
	// until the CloseBootstrapSSH stage removes it.
	SettingBootstrapSSH = "bootstrap_ssh"
	// SettingBootstrapSSHSources optionally restricts that rule to a
	// comma-separated list of CIDRs (default: anywhere).
	SettingBootstrapSSHSources = "bootstrap_ssh_sources"
)

// Stage names.
const (
	StageSSHKey   = "hetzner.ssh_key"
	StageFirewall = "hetzner.firewall"
	StageServer   = "hetzner.server"
	StageCloseSSH = "hetzner.close_bootstrap_ssh"
)

// Output keys recorded by the stages.
const (
	OutputSSHKeyID   = "hetzner.ssh_key_id"
	OutputFirewallID = "hetzner.firewall_id"
	OutputServerID   = "hetzner.server_id"
	OutputServerIPv4 = "server.ipv4" // consumed by bootstrap stages
	OutputSSHClosed  = "hetzner.bootstrap_ssh_closed"
)

// Labels applied to every resource the adapter creates.
const (
	LabelInstance = "munibot.dev/instance"
	LabelRun      = "munibot.dev/run"
	LabelManaged  = "managed-by"
	managedValue  = "munibot"
)

// Config configures the adapter. The zero value talks to the real API.
type Config struct {
	// TokenPurpose overrides the secret purpose; defaults to [TokenPurpose].
	TokenPurpose string
	// Endpoint overrides the API endpoint (tests only).
	Endpoint string
	// HTTPClient overrides the HTTP client.
	HTTPClient *http.Client
	// PollInterval is the delay between status and action polls.
	// Defaults to 3s.
	PollInterval time.Duration
	// ServerTimeout bounds waiting for a server to become ready and for
	// provider actions to finish. Defaults to 5m.
	ServerTimeout time.Duration
	// CallTimeout bounds each individual API request so a stalled
	// connection cannot hang a stage. Defaults to 30s.
	CallTimeout time.Duration
	// UserData is passed to the server at creation. It must be secret-free
	// (for example bootstrap.CloudInit()); its SHA-256 is shown in the plan.
	// Ignored for an existing server, which is never rebuilt.
	UserData []byte
}

type adapter struct {
	cfg Config
}

// Stages returns the ordered Hetzner stages: SSH key, firewall, server.
func Stages(cfg Config) []seed.Stage {
	a := newAdapter(cfg)
	return []seed.Stage{&sshKeyStage{a}, &firewallStage{a}, &serverStage{a}}
}

// CloseBootstrapSSH returns the stage that removes the temporary public SSH
// rule opened by SettingBootstrapSSH. Register it after the host bootstrap
// stages (phase verifying); it is a no-op when the setting is not enabled.
func CloseBootstrapSSH(cfg Config) seed.Stage { return &closeSSHStage{newAdapter(cfg)} }

func newAdapter(cfg Config) *adapter {
	if cfg.TokenPurpose == "" {
		cfg.TokenPurpose = TokenPurpose
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 3 * time.Second
	}
	if cfg.ServerTimeout <= 0 {
		cfg.ServerTimeout = 5 * time.Minute
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = 30 * time.Second
	}
	return &adapter{cfg: cfg}
}

// names are the deterministic resource names for an instance.
type names struct {
	server, firewall, sshKey string
}

func resolveNames(in seed.Inputs) names {
	server := in.Settings[SettingServerName]
	if server == "" {
		server = "munibot-" + in.InstanceID
	}
	return names{server: server, firewall: server + "-fw", sshKey: server + "-ssh"}
}

var labelValuePattern = regexp.MustCompile(`^(?:[A-Za-z0-9](?:[A-Za-z0-9._-]{0,61}[A-Za-z0-9])?)?$`)

// validateInputs returns blocking checks for inputs the adapter cannot use.
func (a *adapter) validateInputs(in seed.Inputs) []seed.Check {
	var checks []seed.Check
	fail := func(name, detail string) {
		checks = append(checks, seed.Check{Name: name, Status: seed.CheckFailed, Blocking: true, Detail: detail})
	}
	if in.Provider.Name != ProviderName {
		fail("provider", fmt.Sprintf("provider %q is not %q", in.Provider.Name, ProviderName))
	}
	if in.Settings[SettingServerType] == "" {
		fail("server_type", "setting server_type is required")
	}
	if in.Settings[SettingImage] == "" {
		fail("image", "setting image is required")
	}
	if in.Provider.Region == "" {
		fail("location", "provider.region (Hetzner location) is required")
	}
	if !labelValuePattern.MatchString(in.InstanceID) || in.InstanceID == "" {
		fail("instance_id", "instance_id is not a valid Hetzner label value (alphanumerics, '.', '_', '-', max 63)")
	}
	if key := in.Settings[SettingSSHPublicKey]; key != "" {
		if _, err := fingerprint(key); err != nil {
			fail("ssh_public_key", "setting ssh_public_key is not a valid SSH public key")
		}
	}
	if in.Settings[SettingBootstrapSSH] != "" && in.Settings[SettingBootstrapSSH] != "true" {
		fail("bootstrap_ssh", "setting bootstrap_ssh must be \"true\" or unset")
	}
	if _, err := bootstrapSources(in); err != nil {
		fail("bootstrap_ssh_sources", err.Error())
	}
	declared := false
	for _, s := range in.Secrets {
		declared = declared || s.Purpose == a.cfg.TokenPurpose
	}
	if !declared {
		fail("hetzner_token", fmt.Sprintf("no secret declared for purpose %q", a.cfg.TokenPurpose))
	}
	return append(checks, seed.Check{
		Name: "hetzner_access", Status: seed.CheckUnverifiable,
		Detail: "planning is offline; token scope, quotas, and name conflicts are checked at apply",
	})
}

// waitActions waits for provider actions, bounded by ServerTimeout. A timeout
// is retryable; the next Check inspects the real state.
func (a *adapter) waitActions(ctx context.Context, c *hcloud.Client, op string, actions ...*hcloud.Action) error {
	wctx, cancel := context.WithTimeout(ctx, a.cfg.ServerTimeout)
	defer cancel()
	if err := c.Action.WaitFor(wctx, actions...); err != nil {
		if ctx.Err() == nil && wctx.Err() != nil {
			return seed.Transient(fmt.Errorf("wait for %s: timed out after %s", op, a.cfg.ServerTimeout))
		}
		return classify("wait for "+op, err, false)
	}
	return nil
}

// client builds an API client from the token declared in the plan.
//
// Project binding is not verified: Hetzner tokens are scoped to one project
// but the API exposes no endpoint that reports the project of the calling
// token. Provider.Project is therefore informational; the operator must
// create the token in the intended project.
func (a *adapter) client(ctx context.Context, sc *seed.StageContext) (*hcloud.Client, error) {
	tok, err := sc.Secret(ctx, a.cfg.TokenPurpose)
	if err != nil {
		return nil, err
	}
	if tok.Reveal() == "" {
		return nil, seed.NeedsOperator(errors.New("hetzner API token is empty"))
	}
	opts := []hcloud.ClientOption{
		hcloud.WithToken(tok.Reveal()),
		hcloud.WithApplication("munibot-seed", ""),
		hcloud.WithRetryOpts(hcloud.RetryOpts{MaxRetries: 0}),
		hcloud.WithPollOpts(hcloud.PollOpts{BackoffFunc: hcloud.ConstantBackoff(a.cfg.PollInterval)}),
	}
	if a.cfg.Endpoint != "" {
		opts = append(opts, hcloud.WithEndpoint(a.cfg.Endpoint))
	}
	// Client.Timeout bounds every request, including each action poll. Adapter
	// timeouts surface as retryable (Uncertain for mutations) via classify.
	httpClient := &http.Client{}
	if a.cfg.HTTPClient != nil {
		cp := *a.cfg.HTTPClient
		httpClient = &cp
	}
	httpClient.Timeout = a.cfg.CallTimeout
	opts = append(opts, hcloud.WithHTTPClient(httpClient))
	return hcloud.NewClient(opts...), nil
}

func resourceLabels(instanceID, runID string) map[string]string {
	return map[string]string{
		LabelManaged:  managedValue,
		LabelInstance: instanceID,
		LabelRun:      runID,
	}
}

func isOwned(labels map[string]string, instanceID string) bool {
	return instanceID != "" && labels[LabelInstance] == instanceID
}

func createdByRun(labels map[string]string, runID string) bool {
	return labels[LabelRun] == runID
}

func conflict(kind, name string) error {
	return seed.NeedsOperator(fmt.Errorf("hetzner %s %q already exists but is not labeled for this MuniBot instance; rename or remove it, or choose another name", kind, name))
}

// classify maps provider errors to seed failure classes. mutation marks
// create/update calls whose outcome is unknown after a lost response.
func classify(op string, err error, mutation bool) error {
	if err == nil {
		return nil
	}
	err = fmt.Errorf("%s: %w", op, err)
	if errors.Is(err, context.Canceled) {
		return err
	}
	switch {
	case hcloud.IsError(err, hcloud.ErrorCodeUnauthorized, hcloud.ErrorCodeForbidden,
		hcloud.ErrorCodeInvalidInput, hcloud.ErrorCodeInvalidServerType,
		hcloud.ErrorCodeResourceLimitExceeded, hcloud.ErrorCodePlacementError,
		hcloud.ErrorCodeProtected, hcloud.ErrorCodeJSONError):
		return seed.NeedsOperator(err)
	case hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded, hcloud.ErrorCodeLocked,
		hcloud.ErrorCodeConflict, hcloud.ErrorCodeMaintenance, hcloud.ErrorCodeResourceUnavailable):
		return seed.Transient(err)
	case mutation:
		// Uniqueness errors, 5xx, and network failures may follow a create
		// that took effect; Check reconciles by name before any retry.
		return seed.Uncertain(err)
	}
	return seed.Transient(err)
}
