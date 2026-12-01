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
	if cfg.Workers.Concurrency.Global != 2 {
		t.Errorf("concurrency.global = %d, want 2", cfg.Workers.Concurrency.Global)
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
	t.Setenv("MUNIBOT_WORKERS__CONCURRENCY__GLOBAL", "4")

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
	if cfg.Workers.Concurrency.Global != 4 {
		t.Errorf("concurrency.global = %d, want 4", cfg.Workers.Concurrency.Global)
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
