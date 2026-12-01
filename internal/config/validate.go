package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// digestImage matches an image reference pinned by content digest.
var digestImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[a-f0-9]{64}$`)

// knownProviders lists the native worker CLIs named in docs/specs/workers.md.
var knownProviders = map[string]bool{
	"claude":   true,
	"codex":    true,
	"copilot":  true,
	"gemini":   true,
	"grok":     true,
	"muse":     true,
	"opencode": true,
}

var (
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	envNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// Issue is one configuration problem at a dotted field path.
type Issue struct {
	Path    string
	Message string
}

// ValidationError reports every configuration problem found, not just the first.
type ValidationError struct {
	Issues []Issue
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("invalid configuration:")
	for _, issue := range e.Issues {
		fmt.Fprintf(&b, "\n  - %s: %s", issue.Path, issue.Message)
	}
	return b.String()
}

// Validate checks the configuration and returns a *ValidationError listing all
// issues, or nil when the configuration is valid.
func (c *Config) Validate() error {
	v := &validator{}

	v.secret("database.url", c.Database.URL, true)

	v.nonEmpty("tailscale.hostname", c.Tailscale.Hostname)
	if c.Tailscale.Hostname != "" && !hostnamePattern.MatchString(c.Tailscale.Hostname) {
		v.add("tailscale.hostname", "must be a lowercase DNS label")
	}
	v.absPath("tailscale.state_dir", c.Tailscale.StateDir)
	v.secret("tailscale.auth_key", c.Tailscale.AuthKey, false)

	v.secret("discord.bot_token", c.Discord.BotToken, c.Discord.Enabled)
	for i, id := range c.Discord.AllowedChannelIDs {
		if strings.TrimSpace(id) == "" {
			v.add(fmt.Sprintf("discord.allowed_channel_ids[%d]", i), "must not be empty")
		}
	}

	v.gitHub(c.GitHub)
	v.workers(c.Workers, c.Projects)

	v.absPath("sandbox.root", c.Sandbox.Root)
	if c.Sandbox.SessionTimeout <= 0 {
		v.add("sandbox.session_timeout", "must be a positive duration")
	}
	switch {
	case c.Sandbox.Image != "" && !digestImage.MatchString(c.Sandbox.Image):
		v.add("sandbox.image", "must be pinned by digest (name@sha256:<64 hex>)")
	case c.Sandbox.Image == "" && c.Workers.Routes.Configured():
		v.add("sandbox.image", "is required when worker routes are configured")
	}

	v.egress(c.Sandbox.Egress, c.Workers.Routes.Configured())

	v.policyMode("policy.default", c.Policy.Default)
	switch c.Policy.PermissionMediation {
	case "", MediationSandbox, MediationRequired:
	default:
		v.add("policy.permission_mediation", "must be %q or %q", MediationSandbox, MediationRequired)
	}
	v.projects(c.Projects)

	return v.err()
}

type validator struct {
	issues []Issue
}

func (v *validator) add(path, format string, args ...any) {
	v.issues = append(v.issues, Issue{Path: path, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) err() error {
	if len(v.issues) == 0 {
		return nil
	}
	return &ValidationError{Issues: v.issues}
}

func (v *validator) nonEmpty(path, value string) {
	if strings.TrimSpace(value) == "" {
		v.add(path, "is required")
	}
}

func (v *validator) absPath(path, value string) {
	if value == "" {
		v.add(path, "is required")
		return
	}
	if !filepath.IsAbs(value) {
		v.add(path, "must be an absolute path")
	}
}

// secret checks that a reference names at most one source. Values are never
// inspected or echoed in messages.
func (v *validator) secret(path string, ref SecretRef, required bool) {
	switch {
	case !ref.IsSet():
		if required {
			v.add(path, "is required; set file or env to a secret reference")
		}
	case ref.File != "" && ref.Env != "":
		v.add(path, "must set only one of file or env")
	case ref.Env != "" && !envNamePattern.MatchString(ref.Env):
		v.add(path+".env", "must be a valid environment variable name")
	}
}

func (v *validator) policyMode(path, mode string) {
	switch mode {
	case PolicyNone, PolicyPlan, PolicyPlanAndPublish:
	default:
		v.add(path, "must be one of %q, %q, or %q", PolicyNone, PolicyPlan, PolicyPlanAndPublish)
	}
}

// gitHub is optional. Once any field is set, the App identity is required in full.
func (v *validator) gitHub(g GitHub) {
	if (g.BotID != 0) != (g.BotLogin != "") {
		v.add("github.bot_id", "bot_id and bot_login must be set together")
	}
	if g.BotID < 0 {
		v.add("github.bot_id", "must be a positive integer")
	}
	if strings.ContainsAny(g.OAuthClientID, " \t\n") {
		v.add("github.oauth_client_id", "must not contain whitespace")
	}
	if g.AppID == 0 && g.InstallationID == 0 && !g.PrivateKey.IsSet() {
		return
	}
	if g.AppID <= 0 {
		v.add("github.app_id", "must be a positive integer")
	}
	if g.InstallationID <= 0 {
		v.add("github.installation_id", "must be a positive integer")
	}
	v.secret("github.private_key", g.PrivateKey, true)
}

func (v *validator) workers(w Workers, projects []Project) {
	enabled := map[string]bool{}
	for i, name := range w.Enabled {
		path := fmt.Sprintf("workers.enabled[%d]", i)
		switch {
		case !knownProviders[name]:
			v.add(path, "unknown provider")
		case enabled[name]:
			v.add(path, "duplicates an earlier provider")
		}
		if knownProviders[name] {
			enabled[name] = true
		}
	}

	for name := range enabled {
		if strings.TrimSpace(w.Versions[name]) == "" {
			v.add("workers.versions."+name, "is required for an enabled provider")
		}
	}
	for name := range w.Versions {
		if !knownProviders[name] {
			v.add("workers.versions."+name, "unknown provider")
		}
	}

	v.workerConfig(w, projects)
	v.pool("workers.capacity.work", w.Capacity.Work)
	v.pool("workers.capacity.chat", w.Capacity.Chat)
}

func (v *validator) pool(path string, p Pool) {
	limits := []struct {
		name  string
		value int
	}{
		{"global", p.Global},
		{"workspace", p.Workspace},
		{"provider", p.Provider},
		{"account", p.Account},
	}
	for _, limit := range limits {
		if limit.value < 1 {
			v.add(path+"."+limit.name, "must be at least 1")
		}
	}
}

func (v *validator) projects(projects []Project) {
	seen := map[string]bool{}
	for i, p := range projects {
		path := fmt.Sprintf("projects[%d]", i)
		v.nonEmpty(path+".name", p.Name)
		if p.Name != "" && seen[p.Name] {
			v.add(path+".name", "duplicates an earlier project name")
		}
		seen[p.Name] = true

		if !repoPattern.MatchString(p.Repo) {
			v.add(path+".repo", "must be in owner/name form")
		}
		v.nonEmpty(path+".base_branch", p.BaseBranch)
		if p.Policy != "" {
			v.policyMode(path+".policy", p.Policy)
		}
		for j, branch := range p.AllowedBranches {
			if strings.TrimSpace(branch) == "" {
				v.add(fmt.Sprintf("%s.allowed_branches[%d]", path, j), "must not be empty")
			}
		}
	}
}

var (
	unsafeNetworks = map[string]bool{"host": true, "bridge": true, "default": true, "none": true, "nat": true}
	egressHost     = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$`)
)

func (v *validator) egress(e Egress, required bool) {
	if e.Network == "" && e.ProxyURL == "" {
		if required {
			v.add("sandbox.egress", "network and proxy_url are required when worker routes are configured; provider CLIs need restricted egress")
		}
		if len(e.AllowedHosts) > 0 {
			v.add("sandbox.egress.allowed_hosts", "requires network and proxy_url")
		}
		if len(e.DenyCIDRs) > 0 {
			v.add("sandbox.egress.deny_cidrs", "requires network and proxy_url")
		}
		return
	}
	if n := strings.ToLower(e.Network); n == "" || unsafeNetworks[n] || strings.Contains(n, ":") {
		v.add("sandbox.egress.network", "must name an operator-created internal Docker network")
	}
	if u, err := url.Parse(e.ProxyURL); err != nil || u.User != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		v.add("sandbox.egress.proxy_url", "must be an http(s) URL without credentials")
	}
	if len(e.AllowedHosts) > 64 {
		v.add("sandbox.egress.allowed_hosts", "must list at most 64 hosts")
	}
	for i, h := range e.AllowedHosts {
		if !egressHost.MatchString(h) {
			v.add(fmt.Sprintf("sandbox.egress.allowed_hosts[%d]", i), "must be a host name, optionally *.-prefixed or with :port")
		}
	}
	if len(e.DenyCIDRs) > 256 {
		v.add("sandbox.egress.deny_cidrs", "must list at most 256 CIDRs")
	}
	for i, c := range e.DenyCIDRs {
		p, err := netip.ParsePrefix(c)
		switch {
		case err != nil:
			v.add(fmt.Sprintf("sandbox.egress.deny_cidrs[%d]", i), "must be an IPv4 or IPv6 CIDR such as 203.0.113.0/24")
		case p.Addr().Is4In6():
			v.add(fmt.Sprintf("sandbox.egress.deny_cidrs[%d]", i), "must not be an IPv4-mapped IPv6 prefix; write the IPv4 CIDR instead")
		}
	}
}
