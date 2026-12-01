package console

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
)

//go:embed templates/settings*.html
var settingsTemplateFS embed.FS

// SettingsStore reads and persists the effective instance configuration for a
// workspace. The composition root supplies the implementation. Apply receives
// a configuration already validated by [config.Config.Validate], and must
// write it only if revision still matches the stored revision, returning an
// error matching [domain.ErrConflict] otherwise. A new revision is issued on
// every successful write.
type SettingsStore interface {
	Config(ctx context.Context, ws domain.WorkspaceID) (cfg config.Config, revision string, err error)
	Apply(ctx context.Context, ws domain.WorkspaceID, cfg config.Config, revision string) error
}

// SecretStatus describes a stored secret without revealing it.
type SecretStatus struct {
	Set bool
}

// SettingsSecrets is the write-only secret store API. Values are passed to
// SetSecret and never read back; only [SecretStatus] is observable.
type SettingsSecrets interface {
	SetSecret(ctx context.Context, ws domain.WorkspaceID, name, value string) error
	SecretStatus(ctx context.Context, ws domain.WorkspaceID, name string) (SecretStatus, error)
}

// settingsSecretNames are the secrets that can be written from the console,
// in display order. Names match the config field paths that reference them.
var settingsSecretNames = []string{"database.url", "tailscale.auth_key", "discord.bot_token", "github.private_key"}

var settingsProviders = []string{"claude", "codex", "copilot", "gemini", "grok", "muse", "opencode"}

var settingsPolicies = []string{config.PolicyNone, config.PolicyPlan, config.PolicyPlanAndPublish}

const maxSettingsSecretBytes = 16 << 10

// SettingsModule serves the configuration pages.
type SettingsModule struct {
	store   SettingsStore
	secrets SettingsSecrets
	log     *slog.Logger
	r       *Router
}

// NewSettingsModule returns the settings page module. secrets may be nil, in
// which case secret management is hidden and writes are rejected.
func NewSettingsModule(store SettingsStore, secrets SettingsSecrets, log *slog.Logger) *SettingsModule {
	if log == nil {
		log = slog.Default()
	}
	return &SettingsModule{store: store, secrets: secrets, log: log}
}

// RegisterRoutes implements [Module]. Viewing and editing both require
// workspace configuration rights because the page exposes secret references.
func (m *SettingsModule) RegisterRoutes(r *Router) {
	m.r = r
	if err := r.AddTemplates(settingsTemplateFS, "templates/settings*.html"); err != nil {
		panic(fmt.Sprintf("console: settings templates: %v", err))
	}
	r.AddNav(NavItem{Label: "Settings", Path: "/settings"})
	const act = domain.ActionConfigureWorkspace
	r.HandleFunc("GET /settings", act, m.show)
	r.HandleFunc("POST /settings/instance", act, m.edit(m.applyInstance))
	r.HandleFunc("POST /settings/providers", act, m.edit(m.applyProviders))
	r.HandleFunc("POST /settings/policy", act, m.edit(m.applyPolicy))
	r.HandleFunc("POST /settings/projects", act, m.edit(m.applyProjectCreate))
	r.HandleFunc("POST /settings/projects/update", act, m.edit(m.applyProjectUpdate))
	r.HandleFunc("POST /settings/projects/delete", act, m.edit(m.applyProjectDelete))
	r.HandleFunc("POST /settings/secrets", act, m.setSecret)
}

type settingsSecretRow struct {
	Name   string
	Ref    string
	Set    bool
	Status string
}

type settingsProviderRow struct {
	Name    string
	Enabled bool
	Version string
}

type settingsProjectRow struct {
	Name     string
	Repo     string
	Base     string
	Branches string
	Policy   string
}

type settingsView struct {
	Saved     string
	Revision  string
	Error     string
	Issues    []config.Issue
	Hostname  string
	Timeout   string
	Discord   bool
	Channels  string
	AppID     string
	InstallID string
	Providers []settingsProviderRow
	Work      config.Pool
	Chat      config.Pool
	Policy    string
	Policies  []string
	Projects  []settingsProjectRow
	Secrets   []settingsSecretRow
	CanSecret bool
}

func (m *SettingsModule) show(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	cfg, rev, err := m.store.Config(r.Context(), sess.WorkspaceID)
	if err != nil {
		m.fail(w, "load config", err)
		return
	}
	v := m.view(r.Context(), sess.WorkspaceID, cfg, rev)
	if s := r.URL.Query().Get("saved"); slices.Contains([]string{"instance", "providers", "policy", "projects", "secret"}, s) {
		v.Saved = s
	}
	m.r.Render(w, r, http.StatusOK, "settings", v)
}

func (m *SettingsModule) view(ctx context.Context, ws domain.WorkspaceID, cfg config.Config, rev string) settingsView {
	v := settingsView{
		Revision:  rev,
		Hostname:  cfg.Tailscale.Hostname,
		Timeout:   cfg.Sandbox.SessionTimeout.String(),
		Discord:   cfg.Discord.Enabled,
		Channels:  strings.Join(cfg.Discord.AllowedChannelIDs, "\n"),
		Work:      cfg.Workers.Capacity.Work,
		Chat:      cfg.Workers.Capacity.Chat,
		Policy:    cfg.Policy.Default,
		Policies:  settingsPolicies,
		CanSecret: m.secrets != nil,
	}
	if cfg.GitHub.AppID != 0 {
		v.AppID = strconv.FormatInt(cfg.GitHub.AppID, 10)
	}
	if cfg.GitHub.InstallationID != 0 {
		v.InstallID = strconv.FormatInt(cfg.GitHub.InstallationID, 10)
	}
	for _, p := range settingsProviders {
		v.Providers = append(v.Providers, settingsProviderRow{
			Name: p, Enabled: slices.Contains(cfg.Workers.Enabled, p), Version: cfg.Workers.Versions[p],
		})
	}
	for _, p := range cfg.Projects {
		v.Projects = append(v.Projects, settingsProjectRow{
			Name: p.Name, Repo: p.Repo, Base: p.BaseBranch, Branches: strings.Join(p.AllowedBranches, "\n"), Policy: p.Policy,
		})
	}
	for _, name := range settingsSecretNames {
		row := settingsSecretRow{Name: name, Ref: settingsRef(settingsSecretRef(cfg, name))}
		if m.secrets != nil {
			st, err := m.secrets.SecretStatus(ctx, ws, name)
			if err != nil {
				m.log.Warn("settings secret status failed", slog.String("secret", name), slog.String("error_code", domain.CodeOf(err)))
				row.Status = "unknown"
			} else if st.Set {
				row.Set = true
			}
		}
		v.Secrets = append(v.Secrets, row)
	}
	return v
}

func settingsSecretRef(cfg config.Config, name string) config.SecretRef {
	switch name {
	case "database.url":
		return cfg.Database.URL
	case "tailscale.auth_key":
		return cfg.Tailscale.AuthKey
	case "discord.bot_token":
		return cfg.Discord.BotToken
	case "github.private_key":
		return cfg.GitHub.PrivateKey
	}
	return config.SecretRef{}
}

// settingsRef renders a reference (never a value) such as "env:DISCORD_TOKEN".
func settingsRef(r config.SecretRef) string {
	switch {
	case r.Env != "":
		return "env:" + r.Env
	case r.File != "":
		return "file:" + r.File
	}
	return ""
}

// settingsMutation edits a copy of the configuration from a submitted form
// and returns any field problems found while parsing.
type settingsMutation func(cfg *config.Config, r *http.Request) []config.Issue

func (m *SettingsModule) edit(mutate settingsMutation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, _ := SessionFrom(r.Context())
		if err := r.ParseForm(); err != nil {
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
		cur, rev, err := m.store.Config(r.Context(), sess.WorkspaceID)
		if err != nil {
			m.fail(w, "load config", err)
			return
		}
		if r.PostForm.Get("revision") != rev {
			m.conflict(w, r, sess.WorkspaceID, cur, rev)
			return
		}
		cand := settingsClone(cur)
		issues := mutate(&cand, r)
		if len(issues) == 0 {
			if verr := cand.Validate(); verr != nil {
				var ve *config.ValidationError
				if !errors.As(verr, &ve) {
					m.fail(w, "validate config", verr)
					return
				}
				issues = ve.Issues
			}
		}
		if len(issues) > 0 {
			v := m.view(r.Context(), sess.WorkspaceID, cand, rev)
			v.Issues = issues
			m.r.Render(w, r, http.StatusUnprocessableEntity, "settings", v)
			return
		}
		if err := m.store.Apply(r.Context(), sess.WorkspaceID, cand, rev); err != nil {
			if errors.Is(err, domain.ErrConflict) {
				if cur, rev, lerr := m.store.Config(r.Context(), sess.WorkspaceID); lerr == nil {
					m.conflict(w, r, sess.WorkspaceID, cur, rev)
					return
				}
			}
			m.fail(w, "apply config", err)
			return
		}
		http.Redirect(w, r, "/settings?saved="+settingsSection(r.URL.Path), http.StatusSeeOther)
	}
}

// conflict shows the current settings with a stale-edit message; nothing is saved.
func (m *SettingsModule) conflict(w http.ResponseWriter, r *http.Request, ws domain.WorkspaceID, cur config.Config, rev string) {
	v := m.view(r.Context(), ws, cur, rev)
	v.Issues = []config.Issue{{Path: "settings", Message: "settings changed since this page was loaded; review the current values below and submit again"}}
	m.r.Render(w, r, http.StatusConflict, "settings", v)
}

func settingsSection(path string) string {
	if strings.HasPrefix(path, "/settings/projects") {
		return "projects"
	}
	return strings.TrimPrefix(path, "/settings/")
}

func settingsClone(c config.Config) config.Config {
	c.Discord.AllowedChannelIDs = slices.Clone(c.Discord.AllowedChannelIDs)
	c.Workers.Enabled = slices.Clone(c.Workers.Enabled)
	versions := make(map[string]string, len(c.Workers.Versions))
	for k, v := range c.Workers.Versions {
		versions[k] = v
	}
	c.Workers.Versions = versions
	projects := make([]config.Project, len(c.Projects))
	for i, p := range c.Projects {
		p.AllowedBranches = slices.Clone(p.AllowedBranches)
		projects[i] = p
	}
	c.Projects = projects
	return c
}

func (m *SettingsModule) fail(w http.ResponseWriter, op string, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, domain.ErrUnavailable) {
		status = http.StatusServiceUnavailable
	}
	m.log.Error("settings request failed", slog.String("op", op), slog.String("error_code", domain.CodeOf(err)))
	http.Error(w, http.StatusText(status), status)
}

func settingsLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func settingsInt(r *http.Request, field, path string, dst *int, issues *[]config.Issue) {
	n, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue(field)))
	if err != nil {
		*issues = append(*issues, config.Issue{Path: path, Message: "must be a whole number"})
		return
	}
	*dst = n
}

func (m *SettingsModule) applyInstance(cfg *config.Config, r *http.Request) []config.Issue {
	var issues []config.Issue
	cfg.Tailscale.Hostname = strings.TrimSpace(r.PostFormValue("hostname"))
	d, err := time.ParseDuration(strings.TrimSpace(r.PostFormValue("session_timeout")))
	if err != nil {
		issues = append(issues, config.Issue{Path: "sandbox.session_timeout", Message: "must be a duration such as 1h"})
	} else {
		cfg.Sandbox.SessionTimeout = d
	}
	cfg.Discord.Enabled = r.PostFormValue("discord_enabled") == "on"
	cfg.Discord.AllowedChannelIDs = settingsLines(r.PostFormValue("discord_channels"))
	for _, f := range []struct {
		field, path string
		dst         *int64
	}{
		{"github_app_id", "github.app_id", &cfg.GitHub.AppID},
		{"github_installation_id", "github.installation_id", &cfg.GitHub.InstallationID},
	} {
		s := strings.TrimSpace(r.PostFormValue(f.field))
		if s == "" {
			*f.dst = 0
			continue
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			issues = append(issues, config.Issue{Path: f.path, Message: "must be a whole number"})
			continue
		}
		*f.dst = n
	}
	return issues
}

func (m *SettingsModule) applyProviders(cfg *config.Config, r *http.Request) []config.Issue {
	var issues []config.Issue
	enabled := r.PostForm["enabled"]
	cfg.Workers.Enabled = nil
	cfg.Workers.Versions = map[string]string{}
	for _, p := range settingsProviders {
		if slices.Contains(enabled, p) {
			cfg.Workers.Enabled = append(cfg.Workers.Enabled, p)
		}
		if v := strings.TrimSpace(r.PostFormValue("version_" + p)); v != "" {
			cfg.Workers.Versions[p] = v
		}
	}
	for _, pool := range []struct {
		prefix string
		dst    *config.Pool
	}{{"work", &cfg.Workers.Capacity.Work}, {"chat", &cfg.Workers.Capacity.Chat}} {
		for _, f := range []struct {
			scope string
			dst   *int
		}{{"global", &pool.dst.Global}, {"workspace", &pool.dst.Workspace}, {"provider", &pool.dst.Provider}, {"account", &pool.dst.Account}} {
			settingsInt(r, pool.prefix+"_"+f.scope, "workers.capacity."+pool.prefix+"."+f.scope, f.dst, &issues)
		}
	}
	return issues
}

func (m *SettingsModule) applyPolicy(cfg *config.Config, r *http.Request) []config.Issue {
	cfg.Policy.Default = r.PostFormValue("default")
	return nil
}

func settingsProjectFromForm(r *http.Request) config.Project {
	p := config.Project{
		Name:            strings.TrimSpace(r.PostFormValue("name")),
		Repo:            strings.TrimSpace(r.PostFormValue("repo")),
		BaseBranch:      strings.TrimSpace(r.PostFormValue("base_branch")),
		AllowedBranches: settingsLines(r.PostFormValue("allowed_branches")),
		Policy:          r.PostFormValue("policy"),
	}
	if p.BaseBranch == "" {
		p.BaseBranch = "main"
	}
	if len(p.AllowedBranches) == 0 {
		p.AllowedBranches = []string{p.BaseBranch}
	}
	return p
}

// applyProjectCreate adds a project and never replaces an existing one.
func (m *SettingsModule) applyProjectCreate(cfg *config.Config, r *http.Request) []config.Issue {
	p := settingsProjectFromForm(r)
	if slices.ContainsFunc(cfg.Projects, func(x config.Project) bool { return x.Name == p.Name }) {
		return []config.Issue{{Path: "projects", Message: "a project with that name already exists"}}
	}
	cfg.Projects = append(cfg.Projects, p)
	return nil
}

// applyProjectUpdate edits an existing project, identified by original_name.
func (m *SettingsModule) applyProjectUpdate(cfg *config.Config, r *http.Request) []config.Issue {
	orig := r.PostFormValue("original_name")
	i := slices.IndexFunc(cfg.Projects, func(x config.Project) bool { return x.Name == orig })
	if i < 0 {
		return []config.Issue{{Path: "projects", Message: "project not found; it may have been removed or renamed"}}
	}
	cfg.Projects[i] = settingsProjectFromForm(r)
	return nil
}

func (m *SettingsModule) applyProjectDelete(cfg *config.Config, r *http.Request) []config.Issue {
	name := r.PostFormValue("name")
	i := slices.IndexFunc(cfg.Projects, func(x config.Project) bool { return x.Name == name })
	if i < 0 {
		return []config.Issue{{Path: "projects", Message: "project not found"}}
	}
	cfg.Projects = slices.Delete(cfg.Projects, i, i+1)
	return nil
}

// setSecret writes a secret through the secret store. The submitted value is
// never rendered, logged, or included in an error.
func (m *SettingsModule) setSecret(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFrom(r.Context())
	name, value := r.PostFormValue("name"), r.PostFormValue("value")
	var problem string
	switch {
	case m.secrets == nil:
		problem = "secret storage is not available"
	case !slices.Contains(settingsSecretNames, name):
		problem = "unknown secret"
	case strings.TrimSpace(value) == "":
		problem = "value is required"
	case len(value) > maxSettingsSecretBytes:
		problem = "value is too large"
	}
	if problem == "" {
		if err := m.secrets.SetSecret(r.Context(), sess.WorkspaceID, name, value); err != nil {
			m.fail(w, "set secret", err)
			return
		}
		http.Redirect(w, r, "/settings?saved=secret", http.StatusSeeOther)
		return
	}
	cfg, rev, err := m.store.Config(r.Context(), sess.WorkspaceID)
	if err != nil {
		m.fail(w, "load config", err)
		return
	}
	v := m.view(r.Context(), sess.WorkspaceID, cfg, rev)
	v.Issues = []config.Issue{{Path: "secret", Message: problem}}
	m.r.Render(w, r, http.StatusUnprocessableEntity, "settings", v)
}
