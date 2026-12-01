package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

const settingsSecretValue = "s3cr3t-value-XYZ9"

type settingsFakeStore struct {
	mu      sync.Mutex
	cfg     config.Config
	applied int
}

func (s *settingsFakeStore) Config(context.Context, domain.WorkspaceID) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return settingsClone(s.cfg), nil
}

func (s *settingsFakeStore) Apply(_ context.Context, _ domain.WorkspaceID, c config.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.applied = c, s.applied+1
	return nil
}

type settingsFakeSecrets struct{ written map[string]string }

func (s *settingsFakeSecrets) SetSecret(_ context.Context, _ domain.WorkspaceID, name, value string) error {
	s.written[name] = value
	return nil
}

func (s *settingsFakeSecrets) SecretStatus(_ context.Context, _ domain.WorkspaceID, name string) (SecretStatus, error) {
	if v, ok := s.written[name]; ok {
		return SecretStatus{Set: true, Last4: v[len(v)-4:]}, nil
	}
	return SecretStatus{}, nil
}

type settingsFixture struct {
	h     http.Handler
	store *settingsFakeStore
	sec   *settingsFakeSecrets
	authz *portstest.Authorizer
	user  domain.User
	ws    domain.WorkspaceID
}

type settingsPrincipals struct{ user domain.User }

func (p settingsPrincipals) ResolvePrincipal(context.Context, domain.ExternalIdentity) (ports.ResolvedPrincipal, error) {
	return ports.ResolvedPrincipal{User: p.user}, nil
}

func newSettingsFixture(t *testing.T, allow bool) *settingsFixture {
	t.Helper()
	f := &settingsFixture{
		authz: &portstest.Authorizer{},
		user:  domain.User{ID: domain.IDFromUUID[domain.UserID](uuid.New())},
		ws:    domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		sec:   &settingsFakeSecrets{written: map[string]string{}},
		store: &settingsFakeStore{cfg: config.Config{
			Database:  config.Database{URL: config.SecretRef{Env: "DB_URL"}},
			Tailscale: config.Tailscale{Hostname: "munibot", StateDir: "/var/lib/munibot"},
			Discord:   config.Discord{BotToken: config.SecretRef{File: "/run/secrets/discord"}},
			Workers: config.Workers{
				Enabled:  []string{"claude"},
				Versions: map[string]string{"claude": "1.0"},
				Capacity: config.Capacity{
					Work: config.Pool{Global: 4, Workspace: 2, Provider: 4, Account: 2},
					Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1},
				},
			},
			Sandbox:  config.Sandbox{Root: "/var/lib/munibot/sandbox", SessionTimeout: time.Hour},
			Policy:   config.Policy{Default: config.PolicyNone},
			Projects: []config.Project{{Name: "app", Repo: "o/app", BaseBranch: "main", AllowedBranches: []string{"main"}}},
		}},
	}
	if allow {
		f.authz.Allow(f.user.ID, f.ws, domain.ActionConfigureWorkspace)
	}
	auth := &portstest.Authenticator[*http.Request]{Func: func(*http.Request) (domain.ExternalIdentity, error) {
		return domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "u1", DisplayName: "Ada"}, nil
	}}
	srv, err := New(Config{
		Authenticator: auth, Principals: settingsPrincipals{f.user}, Authorizer: f.authz, Workspaces: StaticWorkspace(f.ws),
		Modules: []Module{NewSettingsModule(f.store, f.sec, nil)},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.h = srv.Handler()
	return f
}

func (f *settingsFixture) do(method, target string, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func (f *settingsFixture) token(t *testing.T) string {
	t.Helper()
	body := f.do("GET", "/settings", nil).Body.String()
	const marker = `name="csrf-token" content="`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatal("no csrf token in page")
	}
	rest := body[i+len(marker):]
	return rest[:strings.Index(rest, `"`)]
}

func (f *settingsFixture) post(t *testing.T, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	form.Set("csrf_token", f.token(t))
	return f.do("POST", path, form)
}

func TestSettingsAuthz(t *testing.T) {
	f := newSettingsFixture(t, false)
	if w := f.do("GET", "/settings", nil); w.Code != http.StatusForbidden {
		t.Fatalf("GET = %d", w.Code)
	}
	if w := f.do("POST", "/settings/policy", url.Values{"default": {"plan"}}); w.Code != http.StatusForbidden {
		t.Fatalf("POST = %d", w.Code)
	}
	if f.store.applied != 0 {
		t.Fatal("applied without authorization")
	}
	for _, r := range f.authz.Requests {
		if r.Action != domain.ActionConfigureWorkspace {
			t.Errorf("action = %q", r.Action)
		}
	}
}

func TestSettingsShowsEffectiveConfigWithoutSecrets(t *testing.T) {
	f := newSettingsFixture(t, true)
	f.sec.written["discord.bot_token"] = settingsSecretValue
	w := f.do("GET", "/settings", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"munibot", "env:DB_URL", "file:/run/secrets/discord", "ends in XYZ9", "o/app", "plan_and_publish"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, settingsSecretValue) {
		t.Fatal("page leaked secret value")
	}
}

func TestSettingsPostRequiresCSRF(t *testing.T) {
	f := newSettingsFixture(t, true)
	for _, p := range []string{"/settings/instance", "/settings/providers", "/settings/policy", "/settings/projects", "/settings/projects/delete", "/settings/secrets"} {
		if w := f.do("POST", p, url.Values{"default": {"plan"}, "name": {"app"}}); w.Code != http.StatusForbidden {
			t.Errorf("%s without csrf = %d", p, w.Code)
		}
	}
	if f.store.applied != 0 || len(f.sec.written) != 0 {
		t.Fatal("mutated without CSRF token")
	}
}

func TestSettingsPolicyAndValidation(t *testing.T) {
	f := newSettingsFixture(t, true)
	w := f.post(t, "/settings/policy", url.Values{"default": {"plan"}})
	if w.Code != http.StatusSeeOther || f.store.cfg.Policy.Default != config.PolicyPlan {
		t.Fatalf("code %d policy %q", w.Code, f.store.cfg.Policy.Default)
	}
	w = f.post(t, "/settings/policy", url.Values{"default": {"yolo"}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "policy.default") {
		t.Fatalf("code %d body %s", w.Code, w.Body)
	}
	if f.store.cfg.Policy.Default != config.PolicyPlan || f.store.applied != 1 {
		t.Fatal("invalid policy was applied")
	}
}

func TestSettingsProjectsAndProviders(t *testing.T) {
	f := newSettingsFixture(t, true)
	w := f.post(t, "/settings/projects", url.Values{"name": {"api"}, "repo": {"o/api"}})
	if w.Code != http.StatusSeeOther || len(f.store.cfg.Projects) != 2 || f.store.cfg.Projects[1].BaseBranch != "main" {
		t.Fatalf("code %d projects %+v", w.Code, f.store.cfg.Projects)
	}
	if w = f.post(t, "/settings/projects", url.Values{"name": {"bad"}, "repo": {"nope"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad repo = %d", w.Code)
	}
	if w = f.post(t, "/settings/projects/delete", url.Values{"name": {"api"}}); w.Code != http.StatusSeeOther || len(f.store.cfg.Projects) != 1 {
		t.Fatalf("delete code %d", w.Code)
	}
	w = f.post(t, "/settings/providers", url.Values{"enabled": {"codex"}, "work_global": {"x"}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "workers.capacity.work.global") {
		t.Fatalf("providers code %d", w.Code)
	}
}

func TestSettingsSecretsNeverEchoed(t *testing.T) {
	f := newSettingsFixture(t, true)
	w := f.post(t, "/settings/secrets", url.Values{"name": {"discord.bot_token"}, "value": {settingsSecretValue}})
	if w.Code != http.StatusSeeOther || f.sec.written["discord.bot_token"] != settingsSecretValue {
		t.Fatalf("code %d written %v", w.Code, f.sec.written)
	}
	page := f.do("GET", "/settings?saved=secret", nil).Body.String()
	if strings.Contains(page, settingsSecretValue) || !strings.Contains(page, "ends in XYZ9") {
		t.Fatal("secret echoed or status missing")
	}
	// Rejected writes must not echo the submitted value either.
	w = f.post(t, "/settings/secrets", url.Values{"name": {"bogus"}, "value": {settingsSecretValue}})
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), settingsSecretValue) {
		t.Fatalf("code %d, echoed=%v", w.Code, strings.Contains(w.Body.String(), settingsSecretValue))
	}
	if _, ok := f.sec.written["bogus"]; ok {
		t.Fatal("unknown secret written")
	}
}
