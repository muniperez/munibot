// Package config loads and validates MuniBot configuration from a YAML file
// and MUNIBOT_* environment variables.
//
// Secret fields are references (a file path or an environment variable name),
// never secret values. Environment variables override scalar settings and map
// entries; use "__" to separate nested keys, for example
// MUNIBOT_GITHUB__APP_ID. The projects list is YAML-only.
package config

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/v2"
)

const (
	envPrefix = "MUNIBOT_"
	envNest   = "__"
)

// reservedEnv lists MUNIBOT_* variables that are switches for tests or tooling
// rather than configuration keys. They are ignored by Load.
var reservedEnv = map[string]bool{
	"MUNIBOT_SMOKE": true,
	EnvConfigPath:   true,
}

// EnvConfigPath names the environment variable that supplies the config file
// path when no explicit path (such as --config) is given.
const EnvConfigPath = "MUNIBOT_CONFIG"

// Config is the validated MuniBot configuration.
type Config struct {
	Database  Database  `koanf:"database"`
	Tailscale Tailscale `koanf:"tailscale"`
	Discord   Discord   `koanf:"discord"`
	GitHub    GitHub    `koanf:"github"`
	Workers   Workers   `koanf:"workers"`
	Sandbox   Sandbox   `koanf:"sandbox"`
	Policy    Policy    `koanf:"policy"`
	Projects  []Project `koanf:"projects"`
}

// SecretRef points at a secret without containing its value. Exactly one of
// File or Env must be set.
type SecretRef struct {
	File string `koanf:"file"`
	Env  string `koanf:"env"`
}

// IsSet reports whether the reference names a file or an environment variable.
func (r SecretRef) IsSet() bool {
	return r.File != "" || r.Env != ""
}

type Database struct {
	URL SecretRef `koanf:"url"`
}

type Tailscale struct {
	Hostname string    `koanf:"hostname"`
	StateDir string    `koanf:"state_dir"`
	AuthKey  SecretRef `koanf:"auth_key"`
}

type Discord struct {
	Enabled           bool      `koanf:"enabled"`
	BotToken          SecretRef `koanf:"bot_token"`
	AllowedChannelIDs []string  `koanf:"allowed_channel_ids"`
}

// GitHub configures the GitHub App. The section is optional; once any field is
// set, all of them are required.
type GitHub struct {
	AppID          int64     `koanf:"app_id"`
	InstallationID int64     `koanf:"installation_id"`
	PrivateKey     SecretRef `koanf:"private_key"`

	// BotID and BotLogin identify the App's bot user for delivery. Both are
	// optional; when unset, delivery resolves "<slug>[bot]" lazily. Set both or
	// neither.
	BotID    int64  `koanf:"bot_id"`
	BotLogin string `koanf:"bot_login"`
	// OAuthClientID is the public GitHub OAuth client ID used for device-flow
	// linking. It is not a secret and no client secret is configured. Empty
	// disables GitHub device linking.
	OAuthClientID string `koanf:"oauth_client_id"`
}

type Workers struct {
	Enabled  []string          `koanf:"enabled"`
	Versions map[string]string `koanf:"versions"`
	Capacity Capacity          `koanf:"capacity"`
	// Accounts are the isolated provider accounts workers run under.
	Accounts []Account `koanf:"accounts"`
	// Attestations record verified provider, version, account and transport
	// combinations; only attested combinations are selectable.
	Attestations []Attestation `koanf:"attestations"`
	// Routes choose ordered worker candidates per role.
	Routes Routes `koanf:"routes"`
}

// Capacity holds the separate work and chat session pools. Chat slots are
// reserved for chat and are never loaned to work. See
// docs/specs/orchestration.md#dispatch-and-permission-policy.
type Capacity struct {
	Work Pool `koanf:"work"`
	Chat Pool `koanf:"chat"`
}

// Pool caps concurrent sessions at each scope.
type Pool struct {
	Global    int `koanf:"global"`
	Workspace int `koanf:"workspace"`
	Provider  int `koanf:"provider"`
	Account   int `koanf:"account"`
}

type Sandbox struct {
	Root           string        `koanf:"root"`
	SessionTimeout time.Duration `koanf:"session_timeout"`
	// Image is the digest-pinned worker image (name@sha256:...) for planner,
	// implementer, reviewer and check sandboxes. Required when routes are
	// configured.
	Image string `koanf:"image"`
	// Egress is the restricted network for planner, implementer and
	// reviewer sandboxes, whose provider CLIs must reach their APIs.
	// Required when routes are configured. Check sandboxes have no network.
	Egress Egress `koanf:"egress"`
}

// Egress names an operator-created internal Docker network whose only
// route out is an allowlisting HTTP(S) proxy. Docker cannot filter by host
// name; the proxy enforces AllowedHosts.
type Egress struct {
	// Network is a Docker network created with --internal.
	Network string `koanf:"network"`
	// ProxyURL is the allowlisting proxy (http or https, no credentials),
	// exported to sandboxes as HTTP(S)_PROXY.
	ProxyURL string `koanf:"proxy_url"`
	// AllowedHosts documents the hosts the operator's proxy should permit.
	// It is recorded on each sandbox but not enforced by MuniBot; entries are
	// host names, optionally "*." wildcards or ":port".
	AllowedHosts []string `koanf:"allowed_hosts"`
	// DenyCIDRs are extra IPv4 or IPv6 prefixes the egress proxy refuses,
	// for internal networks that use globally routable addresses.
	DenyCIDRs []string `koanf:"deny_cidrs"`
}

type Policy struct {
	Default             string `koanf:"default"`
	PermissionMediation string `koanf:"permission_mediation"`
}

type Project struct {
	Name            string   `koanf:"name"`
	Repo            string   `koanf:"repo"`
	BaseBranch      string   `koanf:"base_branch"`
	AllowedBranches []string `koanf:"allowed_branches"`
	Policy          string   `koanf:"policy"`
}

// Policy modes. Jobs run without approval unless configured otherwise.
const (
	PolicyNone           = "none"
	PolicyPlan           = "plan"
	PolicyPlanAndPublish = "plan_and_publish"

	MediationSandbox  = "sandbox"
	MediationRequired = "required"
)

// defaults are applied before the file and environment are loaded. The pool
// caps are the defaults from docs/specs/orchestration.md.
var defaults = map[string]any{
	"tailscale.hostname":              "munibot",
	"workers.capacity.work.global":    4,
	"workers.capacity.work.workspace": 2,
	"workers.capacity.work.provider":  4,
	"workers.capacity.work.account":   2,
	"workers.capacity.chat.global":    1,
	"workers.capacity.chat.workspace": 1,
	"workers.capacity.chat.provider":  1,
	"workers.capacity.chat.account":   1,
	"sandbox.session_timeout":         "1h",
	"policy.default":                  PolicyNone,
	"policy.permission_mediation":     MediationSandbox,

	"workers.routes.reviewer_distinct_provider": true,
}

// Load reads configuration from the YAML file at path, then applies MUNIBOT_* environment variables on top. The returned error wraps
// *ValidationError when the configuration is invalid. An empty path falls back
// to the MUNIBOT_CONFIG environment variable, so an explicit path wins. Errors never include
// configuration values, because those may be secret.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv(EnvConfigPath)
	}
	k := koanf.New(".")

	if err := k.Load(confmap.Provider(defaults, "."), nil); err != nil {
		return nil, fmt.Errorf("config: load defaults: %w", err)
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read file %q: %w", path, err)
		}
		fileValues, err := yaml.Parser().Unmarshal(raw)
		if err != nil {
			return nil, fmt.Errorf("config: %w", sanitizeYAMLError(err))
		}
		if err := k.Load(confmap.Provider(fileValues, "."), nil); err != nil {
			return nil, fmt.Errorf("config: load file %q: %w", path, err)
		}
	}

	envValues, err := envOverrides(os.Environ())
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := k.Load(confmap.Provider(envValues, "."), nil); err != nil {
		return nil, fmt.Errorf("config: load environment: %w", err)
	}

	var cfg Config
	err = k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{
		Tag: "koanf",
		DecoderConfig: &mapstructure.DecoderConfig{
			WeaklyTypedInput: true,
			// Unknown keys are rejected so misspelled settings and stray
			// secret-looking keys fail loudly instead of being ignored.
			ErrorUnused: true,
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				timeToStringHook,
				mapstructure.StringToTimeDurationHookFunc(),
				mapstructure.StringToSliceHookFunc(","),
			),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("config: decode: %w", sanitizeDecodeError(err))
	}

	applyProjectDefaults(cfg.Projects)
	applyWorkerDefaults(&cfg)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &cfg, nil
}

// envOverrides converts MUNIBOT_* variables into flat dotted keys. It rejects
// names that do not map to a key, two names that map to the same key, and a
// scalar key that collides with a nested key such as MUNIBOT_A and MUNIBOT_A__B.
// Error messages name variables but never include their values.
func envOverrides(environ []string) (map[string]any, error) {
	type override struct {
		name  string
		key   string
		value string
	}

	var overrides []override
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, envPrefix) || reservedEnv[name] {
			continue
		}
		key := strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(name, envPrefix)), envNest, ".")
		if !validEnvKey(key) {
			return nil, fmt.Errorf("environment variable %s does not name a configuration key", name)
		}
		overrides = append(overrides, override{name: name, key: key, value: value})
	}

	values := make(map[string]any, len(overrides))
	owner := make(map[string]string, len(overrides))
	for _, o := range overrides {
		if other, ok := owner[o.key]; ok {
			return nil, fmt.Errorf("environment variables %s and %s both set %s", other, o.name, o.key)
		}
		owner[o.key] = o.name
		values[o.key] = o.value
	}
	for _, scalar := range overrides {
		for _, nested := range overrides {
			if strings.HasPrefix(nested.key, scalar.key+".") {
				return nil, fmt.Errorf("environment variable %s conflicts with nested variable %s", scalar.name, nested.name)
			}
		}
	}
	return values, nil
}

func validEnvKey(key string) bool {
	for _, segment := range strings.Split(key, ".") {
		if segment == "" {
			return false
		}
	}
	return true
}

var yamlLinePattern = regexp.MustCompile(`\bline (\d+)`)

// sanitizeYAMLError keeps the line number and drops the parser's text, which
// can quote the offending value. The YAML parser does not report a column.
func sanitizeYAMLError(err error) error {
	if m := yamlLinePattern.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("YAML syntax error at line %s", m[1])
	}
	return errors.New("YAML syntax error")
}

// sanitizeDecodeError reports field paths and unknown key names only. Other
// mapstructure messages can quote the value that failed to decode.
func sanitizeDecodeError(err error) error {
	var issues []string
	var walk func(error)
	walk = func(err error) {
		if err == nil {
			return
		}
		if multi, ok := err.(interface{ Unwrap() []error }); ok {
			for _, inner := range multi.Unwrap() {
				walk(inner)
			}
			return
		}
		var derr *mapstructure.DecodeError
		if !errors.As(err, &derr) {
			issues = append(issues, "invalid configuration")
			return
		}
		detail := derr.Unwrap()
		if detail != nil && (strings.HasPrefix(detail.Error(), "has invalid keys") || strings.HasPrefix(detail.Error(), "has unset fields")) {
			issues = append(issues, fmt.Sprintf("'%s' %s", derr.Name(), detail))
			return
		}
		issues = append(issues, fmt.Sprintf("'%s' has an invalid type or value", derr.Name()))
	}
	walk(err)
	return errors.New(strings.Join(issues, "; "))
}

// applyProjectDefaults fills project fields that cannot come from koanf
// defaults because projects is a list. The base branch defaults to main and
// the allowed branches default to the base branch.
func applyProjectDefaults(projects []Project) {
	for i := range projects {
		if projects[i].BaseBranch == "" {
			projects[i].BaseBranch = "main"
		}
		if len(projects[i].AllowedBranches) == 0 {
			projects[i].AllowedBranches = []string{projects[i].BaseBranch}
		}
	}
}

// timeToStringHook renders YAML timestamps (an unquoted 2026-01-02 parses as a
// time) back to the string a string field expects: a bare date when it is
// midnight UTC, otherwise RFC 3339.
func timeToStringHook(from, to reflect.Type, data any) (any, error) {
	t, ok := data.(time.Time)
	if !ok || to.Kind() != reflect.String {
		return data, nil
	}
	if t.Location() == time.UTC && t.Equal(t.Truncate(24*time.Hour)) {
		return t.Format(time.DateOnly), nil
	}
	return t.Format(time.RFC3339), nil
}
