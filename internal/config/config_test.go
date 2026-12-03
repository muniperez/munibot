package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
  image: ghcr.io/example/worker@sha256:0000000000000000000000000000000000000000000000000000000000000000
  egress: {network: munibot-egress, proxy_url: "http://egress-proxy:3128"}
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
	if cfg.Policy.PermissionMediation != MediationSandbox {
		t.Errorf("policy.permission_mediation = %q, want sandbox", cfg.Policy.PermissionMediation)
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

func TestLoadPermissionMediation(t *testing.T) {
	isolateEnv(t)
	path := writeConfig(t, minimalYAML+"\npolicy:\n  permission_mediation: required\n")
	if cfg, err := Load(path); err != nil || cfg.Policy.PermissionMediation != MediationRequired {
		t.Fatalf("load required mediation: config=%v err=%v", cfg, err)
	}
	t.Setenv("MUNIBOT_POLICY__PERMISSION_MEDIATION", MediationSandbox)
	if cfg, err := Load(path); err != nil || cfg.Policy.PermissionMediation != MediationSandbox {
		t.Fatalf("override mediation: config=%v err=%v", cfg, err)
	}
	t.Setenv("MUNIBOT_POLICY__PERMISSION_MEDIATION", "invalid-mode")
	_, err := Load(path)
	var verr *ValidationError
	if !errors.As(err, &verr) || len(verr.Issues) != 1 || verr.Issues[0].Path != "policy.permission_mediation" {
		t.Fatalf("load invalid mediation: %v", err)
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
  image: worker:latest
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
		"sandbox.image",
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

func TestLoadUsesMunibotConfigEnv(t *testing.T) {
	isolateEnv(t)
	envPath := writeConfig(t, minimalYAML+"\n")
	good := writeConfig(t, minimalYAML)

	t.Setenv(EnvConfigPath, good)
	if _, err := Load(""); err != nil {
		t.Fatalf("Load with MUNIBOT_CONFIG: %v", err)
	}
	t.Setenv(EnvConfigPath, envPath)
	if _, err := Load(good); err != nil {
		t.Fatalf("explicit path must win over MUNIBOT_CONFIG: %v", err)
	}
}

const workersYAML = minimalYAML + `
projects:
  - {name: example-app, repo: example-org/example-app}
workers:
  enabled: [claude, codex, opencode]
  versions: {claude: "1.0", codex: "2.0", opencode: "3.0"}
  accounts:
    - {id: c1, provider: claude, executable: /bin/claude, version: "1.0", home_dir: /h/c1, credential_mount: /run/c}
    - {id: x1, provider: codex, executable: /bin/codex, version: "2.0", home_dir: /h/x1}
    - {id: o1, provider: opencode, executable: /bin/opencode, version: "3.0", home_dir: /h/o1}
  attestations:
    - {provider: claude, version: "1.0", account: c1, transport: acp, verified_at: 2026-01-02, claims: [auth]}
    - {provider: codex, version: "2.0", account: x1, transport: acp, verified_at: 2026-01-02, claims: [auth]}
    - {provider: opencode, version: "3.0", account: o1, transport: acp, verified_at: 2026-01-02, claims: [auth]}
  routes:
    opencode_models:
      - {requested_model: uncovered-model, account: o1, transport: acp}
    default:
      planner: [{provider: claude, transport: acp, model: m, account: c1}]
      implementer: [{provider: claude, transport: acp, model: m, account: c1}]
      reviewer: [{provider: codex, transport: acp, model: m, account: x1}]
    projects:
      example-app:
        reviewer: [{provider: claude, transport: acp, model: m, account: c1}]
`

func TestWorkerRoutesLoad(t *testing.T) {
	isolateEnv(t)
	cfg, err := Load(writeConfig(t, workersYAML))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	w := cfg.Workers
	if got := w.Accounts[0].Concurrency; got != 2 {
		t.Errorf("concurrency default = %d, want 2", got)
	}
	if !w.Routes.ReviewerDistinctProvider {
		t.Error("reviewer_distinct_provider should default to true")
	}
	if got := w.Routes.For("example-app", RoleReviewer)[0].Provider; got != "claude" {
		t.Errorf("project override provider = %q", got)
	}
	if got := w.Routes.For("example-app", RoleImplementer); len(got) != 1 {
		t.Errorf("project without override should use default, got %d candidates", len(got))
	}
	if m, ok := w.Routes.OpenCodeFor("uncovered-model"); !ok || m.Model != "uncovered-model" || m.Account != "o1" {
		t.Errorf("OpenCodeFor = %+v, %v; want model defaulted to requested", m, ok)
	}
	if _, ok := w.Routes.OpenCodeFor("m"); ok {
		t.Error("covered model must have no OpenCode mapping")
	}
	if w.Routes.For("other", RoleChat) != nil {
		t.Error("chat route is optional")
	}
	if !w.AttestedCandidate(w.Routes.Default.Planner[0]) {
		t.Error("planner candidate should be attested")
	}
}

func TestWorkerRouteValidation(t *testing.T) {
	isolateEnv(t)
	tests := []struct{ name, from, to, want string }{
		{"unattested transport", `transport: acp, model: m, account: c1}]
      implementer`, `transport: exec, model: m, account: c1}]
      implementer`, "not attested"},
		{"opencode as native fallback", "implementer: [{provider: claude, transport: acp, model: m, account: c1}]", "implementer: [{provider: claude, transport: acp, model: m, account: c1}, {provider: opencode, transport: acp, model: u, account: o1}]", "implementer[1].provider"},
		{"opencode effective model covered", "requested_model: uncovered-model, account: o1, transport: acp", "requested_model: uncovered-model, account: o1, transport: acp, model: m", "opencode_models[0].model"},
		{"opencode maps covered model", "requested_model: uncovered-model", "requested_model: m", "opencode_models[0].requested_model"},
		{"unknown project override", "      example-app:\n        reviewer", "      ghost:\n        reviewer", "workers.routes.projects.ghost"},
		{"unclean home", "home_dir: /h/x1", "home_dir: /h/../h/x1", "workers.accounts[1].home_dir"},
		{"root mount", "credential_mount: /run/c", "credential_mount: /", "must not be the filesystem root"},
		{"trailing slash mount", "credential_mount: /run/c", "credential_mount: /run/c/", "credential_mount"},
		{"unknown account", "account: x1}]\n    projects", "account: nope}]\n    projects", "reviewer[0].account: references an unknown account"},
		{"bad verified_at", `account: c1, transport: acp, verified_at: 2026-01-02`, `account: c1, transport: acp, verified_at: nonsense`, "workers.attestations[0].verified_at"},
		{"shared home", "home_dir: /h/x1", "home_dir: /h/c1", "must be isolated"},
		{"relative mount", "credential_mount: /run/c", "credential_mount: run/c", "credential_mount"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := strings.Replace(workersYAML, tt.from, tt.to, 1)
			if content == workersYAML {
				t.Fatal("test substitution did not apply")
			}
			_, err := Load(writeConfig(t, content))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestGitHubBotIdentityMustBePaired(t *testing.T) {
	isolateEnv(t)
	_, err := Load(writeConfig(t, minimalYAML+"\ngithub:\n  bot_id: 5\n"))
	if err == nil || !strings.Contains(err.Error(), "bot_id and bot_login") {
		t.Fatalf("error = %v", err)
	}
	if _, err := Load(writeConfig(t, minimalYAML+"\ngithub:\n  oauth_client_id: Iv1.abc\n")); err != nil {
		t.Fatalf("oauth client id alone should be valid: %v", err)
	}
}

func TestValidationDoesNotEchoValues(t *testing.T) {
	isolateEnv(t)
	content := strings.Replace(workersYAML, "account: x1}]\n    projects", "account: sekrit-acct}]\n    projects", 1)
	_, err := Load(writeConfig(t, content))
	if err == nil || !strings.Contains(err.Error(), "workers.routes.default.reviewer[0].account") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "sekrit-acct") {
		t.Fatalf("error echoes a configured value: %v", err)
	}
}

func TestInvalidEnabledProviderIsNotEchoedViaVersions(t *testing.T) {
	isolateEnv(t)
	_, err := Load(writeConfig(t, minimalYAML+"\nworkers:\n  enabled: [sekrit-provider]\n"))
	if err == nil || !strings.Contains(err.Error(), "workers.enabled[0]") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(err.Error(), "sekrit-provider") {
		t.Fatalf("error echoes a configured value: %v", err)
	}
}

func TestSandboxImageRequiredWithRoutes(t *testing.T) {
	isolateEnv(t)
	noImage := strings.Replace(workersYAML, "  image: ghcr.io/example/worker@sha256:0000000000000000000000000000000000000000000000000000000000000000\n", "", 1)
	_, err := Load(writeConfig(t, noImage))
	var verr *ValidationError
	if !errors.As(err, &verr) || len(verr.Issues) != 1 || verr.Issues[0].Path != "sandbox.image" {
		t.Fatalf("Load = %v, want only a sandbox.image issue", err)
	}
}

func TestSandboxEgressRequiredWithRoutes(t *testing.T) {
	isolateEnv(t)
	noEgress := strings.Replace(workersYAML, "  egress: {network: munibot-egress, proxy_url: \"http://egress-proxy:3128\"}\n", "", 1)
	_, err := Load(writeConfig(t, noEgress))
	var verr *ValidationError
	if !errors.As(err, &verr) || len(verr.Issues) != 1 || verr.Issues[0].Path != "sandbox.egress" {
		t.Fatalf("Load = %v, want only a sandbox.egress issue", err)
	}
	bad := strings.Replace(workersYAML, "network: munibot-egress, proxy_url: \"http://egress-proxy:3128\"", "network: host, proxy_url: \"http://u:p@proxy:3128\"", 1)
	_, err = Load(writeConfig(t, bad))
	if !errors.As(err, &verr) || len(verr.Issues) != 2 {
		t.Fatalf("Load = %v, want network and proxy_url issues", err)
	}
}

func TestSandboxEgressDenyCIDRs(t *testing.T) {
	isolateEnv(t)
	const base = "egress: {network: munibot-egress, proxy_url: \"http://egress-proxy:3128\""
	ok := strings.Replace(workersYAML, base, base+", deny_cidrs: [203.0.113.0/24, \"2001:db8::/32\"]", 1)
	cfg, err := Load(writeConfig(t, ok))
	if err != nil || len(cfg.Sandbox.Egress.DenyCIDRs) != 2 {
		t.Fatalf("Load = %v, %v; want two deny_cidrs", cfg, err)
	}
	bad := strings.Replace(workersYAML, base, base+", deny_cidrs: [203.0.113.0/24, nonsense, 10.0.0.1]", 1)
	_, err = Load(writeConfig(t, bad))
	var verr *ValidationError
	if !errors.As(err, &verr) || len(verr.Issues) != 2 || verr.Issues[0].Path != "sandbox.egress.deny_cidrs[1]" {
		t.Fatalf("Load = %v, want issues for deny_cidrs[1] and [2]", err)
	}
}

func TestSandboxEgressDenyCIDRLimits(t *testing.T) {
	isolateEnv(t)
	const base = "egress: {network: munibot-egress, proxy_url: \"http://egress-proxy:3128\""
	list := func(n int) string {
		var cs []string
		for i := range n {
			cs = append(cs, fmt.Sprintf("\"2001:db8:%x::/48\"", i))
		}
		return ", deny_cidrs: [" + strings.Join(cs, ",") + "]"
	}
	if _, err := Load(writeConfig(t, strings.Replace(workersYAML, base, base+list(256), 1))); err != nil {
		t.Fatalf("256 CIDRs: %v", err)
	}
	if _, err := Load(writeConfig(t, strings.Replace(workersYAML, base, base+list(257), 1))); err == nil {
		t.Fatal("257 CIDRs loaded")
	}
	mapped := strings.Replace(workersYAML, base, base+", deny_cidrs: [\"::ffff:10.0.0.0/104\"]", 1)
	if _, err := Load(writeConfig(t, mapped)); err == nil {
		t.Fatal("IPv4-mapped CIDR loaded")
	}
}

func TestAccountHomesMustNotOverlap(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "claude")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	for name, second := range map[string]string{
		"nested":  filepath.Join(real, "codex"),
		"parent":  base,
		"symlink": filepath.Join(base, "alias"),
	} {
		t.Run(name, func(t *testing.T) {
			w := Workers{
				Enabled:  []string{"claude", "codex"},
				Versions: map[string]string{"claude": "1", "codex": "1"},
				Accounts: []Account{
					{ID: "a", Provider: "claude", Executable: "/bin/claude", Version: "1", HomeDir: real, Concurrency: 1},
					{ID: "b", Provider: "codex", Executable: "/bin/codex", Version: "1", HomeDir: second, Concurrency: 1},
				},
			}
			var v validator
			v.workers(w, nil)
			if !slices.ContainsFunc(v.issues, func(i Issue) bool { return i.Path == "workers.accounts[1].home_dir" }) {
				t.Fatalf("issues = %+v, want an overlapping home_dir issue", v.issues)
			}
		})
	}
}
