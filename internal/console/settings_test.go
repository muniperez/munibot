package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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
	rev     int
	applied int
}

func (s *settingsFakeStore) Config(context.Context, domain.WorkspaceID) (config.Config, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return settingsClone(s.cfg), strconv.Itoa(s.rev), nil
}

func (s *settingsFakeStore) Apply(_ context.Context, _ domain.WorkspaceID, c config.Config, rev string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev != strconv.Itoa(s.rev) {
		return domain.Permanent(domain.KindConflict, "stale", "stale", nil)
	}
	s.cfg, s.rev, s.applied = c, s.rev+1, s.applied+1
	return nil
}

type settingsFakeSecrets struct{ written map[string]string }

func (s *settingsFakeSecrets) SetSecret(_ context.Context, _ domain.WorkspaceID, name, value string) error {
	s.written[name] = value
	return nil
}

func (s *settingsFakeSecrets) SecretStatus(_ context.Context, _ domain.WorkspaceID, name string) (SecretStatus, error) {
	if _, ok := s.written[name]; ok {
		return SecretStatus{Set: true}, nil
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

func (f *settingsFixture) meta(t *testing.T, marker string) string {
	t.Helper()
	body := f.do("GET", "/settings", nil).Body.String()
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("page missing %q", marker)
	}
	rest := body[i+len(marker):]
	return rest[:strings.Index(rest, `"`)]
}

func (f *settingsFixture) token(t *testing.T) string {
	return f.meta(t, `name="csrf-token" content="`)
}

// post submits form with the current CSRF token and revision.
func (f *settingsFixture) post(t *testing.T, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	form.Set("csrf_token", f.token(t))
	if form.Get("revision") == "" {
		form.Set("revision", f.meta(t, `name="revision" value="`))
	}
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
	for _, want := range []string{"munibot", "env:DB_URL", "file:/run/secrets/discord", "o/app", "plan_and_publish"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, settingsSecretValue) || strings.Contains(body, "XYZ9") {
		t.Fatal("page leaked secret value")
	}
}

func TestSettingsPostRequiresCSRF(t *testing.T) {
	f := newSettingsFixture(t, true)
	for _, p := range []string{"/settings/instance", "/settings/providers", "/settings/policy", "/settings/projects", "/settings/projects/update", "/settings/projects/delete", "/settings/secrets"} {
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
	if w = f.post(t, "/settings/projects", url.Values{"name": {"api"}, "repo": {"o/other"}}); w.Code != http.StatusUnprocessableEntity || f.store.cfg.Projects[1].Repo != "o/api" {
		t.Fatalf("create over existing = %d", w.Code)
	}
	if w = f.post(t, "/settings/projects", url.Values{"name": {"bad"}, "repo": {"nope"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad repo = %d", w.Code)
	}
	if w = f.post(t, "/settings/projects/update", url.Values{"original_name": {"api"}, "name": {"api2"}, "repo": {"o/api"}}); w.Code != http.StatusSeeOther || f.store.cfg.Projects[1].Name != "api2" {
		t.Fatalf("update code %d", w.Code)
	}
	// A stale form for the renamed project must not recreate it.
	if w = f.post(t, "/settings/projects/update", url.Values{"original_name": {"api"}, "name": {"api"}, "repo": {"o/api"}}); w.Code != http.StatusUnprocessableEntity || len(f.store.cfg.Projects) != 2 {
		t.Fatalf("stale update = %d, projects %d", w.Code, len(f.store.cfg.Projects))
	}
	if w = f.post(t, "/settings/projects/delete", url.Values{"name": {"api2"}}); w.Code != http.StatusSeeOther || len(f.store.cfg.Projects) != 1 {
		t.Fatalf("delete code %d", w.Code)
	}
	if w = f.post(t, "/settings/projects/delete", url.Values{"name": {"api2"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale delete = %d", w.Code)
	}
	w = f.post(t, "/settings/providers", url.Values{"enabled": {"codex"}, "work_global": {"x"}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "workers.capacity.work.global") {
		t.Fatalf("providers code %d", w.Code)
	}
}

func TestSettingsStaleRevisionRejected(t *testing.T) {
	f := newSettingsFixture(t, true)
	stale := f.meta(t, `name="revision" value="`)
	if w := f.post(t, "/settings/policy", url.Values{"default": {"plan"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("first save = %d", w.Code)
	}
	w := f.post(t, "/settings/policy", url.Values{"default": {"plan_and_publish"}, "revision": {stale}})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "settings changed") || f.store.cfg.Policy.Default != config.PolicyPlan {
		t.Fatalf("code %d policy %q", w.Code, f.store.cfg.Policy.Default)
	}
	if w = f.post(t, "/settings/policy", url.Values{"default": {"plan"}, "revision": {"999"}}); w.Code != http.StatusConflict {
		t.Fatalf("bogus revision = %d", w.Code)
	}
}

// Header CSRF leaves the body unparsed until the handler reads it; saving
// providers must still see the submitted checkboxes.
func TestSettingsHeaderCSRFProviders(t *testing.T) {
	f := newSettingsFixture(t, true)
	form := url.Values{
		"enabled": {"claude", "codex"}, "version_claude": {"1.0"}, "version_codex": {"2.0"},
		"revision":    {f.meta(t, `name="revision" value="`)},
		"work_global": {"4"}, "work_workspace": {"2"}, "work_provider": {"4"}, "work_account": {"2"},
		"chat_global": {"1"}, "chat_workspace": {"1"}, "chat_provider": {"1"}, "chat_account": {"1"},
	}
	req := httptest.NewRequest("POST", "/settings/providers", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-CSRF-Token", f.token(t))
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || len(f.store.cfg.Workers.Enabled) != 2 {
		t.Fatalf("code %d enabled %v body %s", w.Code, f.store.cfg.Workers.Enabled, w.Body)
	}
}

func TestSettingsSecretsNeverEchoed(t *testing.T) {
	f := newSettingsFixture(t, true)
	w := f.post(t, "/settings/secrets", url.Values{"name": {"discord.bot_token"}, "value": {settingsSecretValue}})
	if w.Code != http.StatusSeeOther || f.sec.written["discord.bot_token"] != settingsSecretValue {
		t.Fatalf("code %d written %v", w.Code, f.sec.written)
	}
	page := f.do("GET", "/settings?saved=secret", nil).Body.String()
	if strings.Contains(page, settingsSecretValue) || strings.Contains(page, "XYZ9") || !strings.Contains(page, "<td>set</td>") {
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
