// Package config loads and validates MuniBot configuration from a YAML file
// and MUNIBOT_* environment variables.
//
// Secret fields are references (a file path or an environment variable name),
// never secret values. Environment variables use "__" to separate nested keys,
// for example MUNIBOT_GITHUB__APP_ID.
package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

const (
	envPrefix = "MUNIBOT_"
	envNest   = "__"
)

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
}

type Workers struct {
	Enabled     []string          `koanf:"enabled"`
	Versions    map[string]string `koanf:"versions"`
	Concurrency Concurrency       `koanf:"concurrency"`
}

type Concurrency struct {
	Global      int            `koanf:"global"`
	PerProvider map[string]int `koanf:"per_provider"`
}

type Sandbox struct {
	Root           string        `koanf:"root"`
	SessionTimeout time.Duration `koanf:"session_timeout"`
}

type Policy struct {
	Default string `koanf:"default"`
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
)

// defaults are applied before the file and environment are loaded.
var defaults = map[string]any{
	"tailscale.hostname":         "munibot",
	"workers.concurrency.global": 2,
	"sandbox.session_timeout":    "1h",
	"policy.default":             PolicyNone,
}

// Load reads configuration from the YAML file at path, when path is non-empty,
// then applies MUNIBOT_* environment variables on top. The returned error wraps
// *ValidationError when the configuration is invalid.
func Load(path string) (*Config, error) {
	k := koanf.New(".")

	if err := k.Load(confmap.Provider(defaults, "."), nil); err != nil {
		return nil, fmt.Errorf("config: load defaults: %w", err)
	}
	if path != "" {
		if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
			return nil, fmt.Errorf("config: load file %q: %w", path, err)
		}
	}
	if err := k.Load(env.Provider(envPrefix, ".", envKey), nil); err != nil {
		return nil, fmt.Errorf("config: load environment: %w", err)
	}

	var cfg Config
	err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{
		Tag: "koanf",
		DecoderConfig: &mapstructure.DecoderConfig{
			WeaklyTypedInput: true,
			// Unknown keys are rejected so misspelled settings and stray
			// secret-looking keys fail loudly instead of being ignored.
			ErrorUnused: true,
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				mapstructure.StringToTimeDurationHookFunc(),
				mapstructure.StringToSliceHookFunc(","),
			),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	applyProjectDefaults(cfg.Projects)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &cfg, nil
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

// envKey maps MUNIBOT_GITHUB__APP_ID to github.app_id.
func envKey(s string) string {
	key := strings.ToLower(strings.TrimPrefix(s, envPrefix))
	return strings.ReplaceAll(key, envNest, ".")
}
