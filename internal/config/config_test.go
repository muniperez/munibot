package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const minimalYAML = `
database:
  url:
    file: /etc/munibot/secrets/database-url
tailscale:
  state_dir: /var/lib/munibot/tsnet
sandbox:
  root: /var/lib/munibot/worktrees
`

// writeConfig writes synthetic YAML to a temporary file and returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "munibot.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// isolateEnv hides any MUNIBOT_* variables from the host for one test.
func isolateEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, envPrefix) {
			continue
		}
		value := os.Getenv(key)
		os.Unsetenv(key)
		t.Cleanup(func() { os.Setenv(key, value) })
	}
}

func TestExampleConfigLoads(t *testing.T) {
	isolateEnv(t)

	cfg, err := Load(filepath.Join("..", "..", "example", "munibot.yaml"))
	if err != nil {
		t.Fatalf("example config is invalid: %v", err)
	}
	if got := cfg.Projects[0].AllowedBranches; len(got) != 1 || got[0] != "main" {
		t.Errorf("example allowed_branches = %v, want [main]", got)
	}
}

func TestLoadValidatesSecretRefWhenDiscordDisabled(t *testing.T) {
	isolateEnv(t)
	content := minimalYAML + `
discord:
  enabled: false
  bot_token:
    file: /etc/munibot/secrets/discord-bot-token
    env: SYNTHETIC_DISCORD_TOKEN
`
	_, err := Load(writeConfig(t, content))
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("Load error = %v, want *ValidationError", err)
	}
	if len(verr.Issues) != 1 || verr.Issues[0].Path != "discord.bot_token" {
		t.Errorf("issues = %+v, want one discord.bot_token issue", verr.Issues)
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	isolateEnv(t)

	cfg, err := Load(writeConfig(t, minimalYAML))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Tailscale.Hostname != "munibot" {
		t.Errorf("hostname = %q, want munibot", cfg.Tailscale.Hostname)
	}
	if cfg.Policy.Default != PolicyNone {
		t.Errorf("policy.default = %q, want %q", cfg.Policy.Default, PolicyNone)
	}
	if got := cfg.Workers.Capacity.Work; got != (Pool{Global: 4, Workspace: 2, Provider: 4, Account: 2}) {
		t.Errorf("work capacity = %+v, want spec defaults 4/2/4/2", got)
	}
	if got := cfg.Workers.Capacity.Chat; got != (Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}) {
		t.Errorf("chat capacity = %+v, want spec defaults 1/1/1/1", got)
	}
	if cfg.Sandbox.SessionTimeout != time.Hour {
		t.Errorf("session_timeout = %v, want 1h", cfg.Sandbox.SessionTimeout)
	}
	if cfg.Database.URL.File != "/etc/munibot/secrets/database-url" {
		t.Errorf("database.url.file = %q", cfg.Database.URL.File)
	}
}

func TestLoadEnvironmentOverridesFileAndNests(t *testing.T) {
	isolateEnv(t)
	t.Setenv("MUNIBOT_DATABASE__URL__FILE", "")
	t.Setenv("MUNIBOT_DATABASE__URL__ENV", "SYNTHETIC_DATABASE_URL")
	t.Setenv("MUNIBOT_GITHUB__APP_ID", "999")
	t.Setenv("MUNIBOT_GITHUB__INSTALLATION_ID", "1000")
	t.Setenv("MUNIBOT_GITHUB__PRIVATE_KEY__ENV", "SYNTHETIC_GITHUB_KEY")
	t.Setenv("MUNIBOT_WORKERS__ENABLED", "claude,gemini")
	t.Setenv("MUNIBOT_WORKERS__VERSIONS__CLAUDE", "0.0.0-example")
	t.Setenv("MUNIBOT_WORKERS__VERSIONS__GEMINI", "0.0.0-example")
	t.Setenv("MUNIBOT_WORKERS__CAPACITY__WORK__GLOBAL", "6")

	cfg, err := Load(writeConfig(t, minimalYAML))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Database.URL.Env != "SYNTHETIC_DATABASE_URL" {
		t.Errorf("database.url.env = %q", cfg.Database.URL.Env)
	}
	if cfg.GitHub.AppID != 999 || cfg.GitHub.InstallationID != 1000 {
		t.Errorf("github ids = %d/%d, want 999/1000", cfg.GitHub.AppID, cfg.GitHub.InstallationID)
	}
	if got := strings.Join(cfg.Workers.Enabled, ","); got != "claude,gemini" {
		t.Errorf("workers.enabled = %q, want claude,gemini", got)
	}
	if cfg.Workers.Capacity.Work.Global != 6 {
		t.Errorf("work.global = %d, want 6", cfg.Workers.Capacity.Work.Global)
	}
}

func TestLoadIgnoresReservedTestSwitch(t *testing.T) {
	isolateEnv(t)
	t.Setenv("MUNIBOT_SMOKE", "1")

	if _, err := Load(writeConfig(t, minimalYAML)); err != nil {
		t.Fatalf("Load rejected reserved MUNIBOT_SMOKE: %v", err)
	}
}

func TestLoadRejectsScalarNestedEnvConflict(t *testing.T) {
	isolateEnv(t)
	t.Setenv("MUNIBOT_SANDBOX", "synthetic-scalar")
	t.Setenv("MUNIBOT_SANDBOX__ROOT", "/var/lib/munibot/worktrees")

	_, err := Load(writeConfig(t, minimalYAML))
	if err == nil {
		t.Fatal("Load accepted conflicting scalar and nested environment keys")
	}
	for _, name := range []string{"MUNIBOT_SANDBOX", "MUNIBOT_SANDBOX__ROOT"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not name %s", err, name)
		}
	}
	if strings.Contains(err.Error(), "synthetic-scalar") {
		t.Errorf("error leaks environment value: %v", err)
	}
}

func TestLoadSanitizesYAMLSyntaxError(t *testing.T) {
	isolateEnv(t)
	const secret = "synthetic-secret-value-456"
	content := "tailscale:\n  hostname: \"" + secret + "\n  state_dir: /var/lib/munibot/tsnet\n"

	_, err := Load(writeConfig(t, content))
	if err == nil {
		t.Fatal("Load accepted malformed YAML")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("YAML error leaks value: %v", err)
	}
	if !strings.Contains(err.Error(), "line") {
		t.Errorf("YAML error %q lacks a line number", err)
	}
}

func TestLoadSanitizesDecodeError(t *testing.T) {
	isolateEnv(t)
	const secret = "synthetic-secret-value-789"
	content := minimalYAML + "\ngithub:\n  app_id: " + secret + "\n"

	_, err := Load(writeConfig(t, content))
	if err == nil {
		t.Fatal("Load accepted a non-numeric app_id")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("decode error leaks value: %v", err)
	}
	if !strings.Contains(err.Error(), "github.app_id") {
		t.Errorf("decode error %q does not name github.app_id", err)
	}
}

func TestLoadRejectsInlineSecretValueWithoutEchoingIt(t *testing.T) {
	isolateEnv(t)
	const secret = "synthetic-secret-value-123"
	content := `
database:
  url: postgres://user:` + secret + `@db.example.test/munibot
tailscale:
  state_dir: /var/lib/munibot/tsnet
sandbox:
  root: /var/lib/munibot/worktrees
`
	_, err := Load(writeConfig(t, content))
	if err == nil {
		t.Fatal("Load accepted an inline secret value")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks secret value: %v", err)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	isolateEnv(t)
	content := minimalYAML + "\nsecrets:\n  token: synthetic\n"
	if _, err := Load(writeConfig(t, content)); err == nil {
		t.Fatal("Load accepted an unknown top-level key")
	}
}

func TestValidateReportsAllIssuesWithPaths(t *testing.T) {
	isolateEnv(t)
	content := `
database:
  url:
    file: /etc/munibot/secrets/database-url
    env: SYNTHETIC_DATABASE_URL
tailscale:
  hostname: Not_Valid
  state_dir: relative/tsnet
discord:
  enabled: true
github:
  app_id: 0
  installation_id: 5
workers:
  enabled: [claude, unknown-cli, claude]
  versions: {}
sandbox:
  root: relative/worktrees
policy:
  default: always
projects:
  - name: app
    repo: not-a-repo
    base_branch: main
    policy: maybe
  - name: app
    repo: example-org/example-app
    base_branch: main
`
	_, err := Load(writeConfig(t, content))
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("Load error = %v, want *ValidationError", err)
	}

	want := []string{
		"database.url",
		"tailscale.hostname",
		"tailscale.state_dir",
		"discord.bot_token",
		"github.app_id",
		"github.private_key",
		"workers.enabled[1]",
		"workers.enabled[2]",
		"workers.versions.claude",
		"sandbox.root",
		"policy.default",
		"projects[0].repo",
		"projects[0].policy",
		"projects[1].name",
	}
	got := map[string]bool{}
	for _, issue := range verr.Issues {
		got[issue.Path] = true
	}
	for _, path := range want {
		if !got[path] {
			t.Errorf("missing issue for %s; got %+v", path, verr.Issues)
		}
	}
}
