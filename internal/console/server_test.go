package console

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

type resolver struct {
	user domain.User
	err  error
}

func (r resolver) ResolvePrincipal(context.Context, domain.ExternalIdentity) (ports.ResolvedPrincipal, error) {
	return ports.ResolvedPrincipal{User: r.user}, r.err
}

type fixture struct {
	srv   *Server
	authz *portstest.Authorizer
	user  domain.User
	ws    domain.WorkspaceID
	h     http.Handler
}

func newFixture(t *testing.T, authed bool, res func(*resolver)) *fixture {
	t.Helper()
	f := &fixture{
		authz: &portstest.Authorizer{},
		user:  domain.User{ID: domain.IDFromUUID[domain.UserID](uuid.New())},
		ws:    domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
	}
	auth := &portstest.Authenticator[*http.Request]{}
	if authed {
		auth.Func = func(*http.Request) (domain.ExternalIdentity, error) {
			return domain.ExternalIdentity{Provider: domain.ProviderTailscale, Subject: "u1", DisplayName: "Ada"}, nil
		}
	}
	r := resolver{user: f.user}
	if res != nil {
		res(&r)
	}
	srv, err := New(Config{Authenticator: auth, Principals: r, Authorizer: f.authz, Workspaces: StaticWorkspace(f.ws),
		Readiness: []ReadinessCheck{func(context.Context) error { return nil }}})
	if err != nil {
		t.Fatal(err)
	}
	srv.router.HandleFunc("POST /act", domain.ActionSubmitWork, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	f.srv, f.h = srv, srv.Handler()
	return f
}

func (f *fixture) do(method, target string, hdr map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, req)
	return w
}

func TestFailClosed(t *testing.T) {
	t.Run("unauthenticated", func(t *testing.T) {
		f := newFixture(t, false, nil)
		if w := f.do("GET", "/", nil, ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("unknown principal", func(t *testing.T) {
		f := newFixture(t, true, func(r *resolver) {
			r.err = domain.Permanent(domain.KindPermissionDenied, "unknown_principal", "access denied", nil)
		})
		if w := f.do("GET", "/", nil, ""); w.Code != http.StatusForbidden {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("no grant", func(t *testing.T) {
		f := newFixture(t, true, nil)
		if w := f.do("GET", "/", nil, ""); w.Code != http.StatusForbidden {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("authorizer unavailable", func(t *testing.T) {
		f := newFixture(t, true, nil)
		f.authz.Err = domain.Permanent(domain.KindUnavailable, "down", "down", nil)
		if w := f.do("GET", "/", nil, ""); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("got %d", w.Code)
		}
	})
	t.Run("opaque error", func(t *testing.T) {
		f := newFixture(t, true, func(r *resolver) { r.err = errors.New("boom") })
		if w := f.do("GET", "/", nil, ""); w.Code != http.StatusInternalServerError {
			t.Fatalf("got %d", w.Code)
		}
	})
}

func TestHomeAndSecurityHeaders(t *testing.T) {
	f := newFixture(t, true, nil)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	w := f.do("GET", "/", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{"Ada", "/static/htmx.min.js", `name="csrf-token"`, "manifest.webmanifest"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
		t.Errorf("csp = %q", csp)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", w.Header())
	}
	if len(f.authz.Requests) != 1 || f.authz.Requests[0].Source.Source != domain.SourceConsole || f.authz.Requests[0].WorkspaceID != f.ws {
		t.Errorf("authz requests = %+v", f.authz.Requests)
	}
}

func TestCSRF(t *testing.T) {
	f := newFixture(t, true, nil)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead, domain.ActionSubmitWork)
	home := f.do("GET", "/", nil, "")
	body := home.Body.String()
	i := strings.Index(body, `name="csrf-token" content="`)
	if i < 0 {
		t.Fatal("no token in page")
	}
	tok := body[i+len(`name="csrf-token" content="`):]
	tok = tok[:strings.Index(tok, `"`)]

	if w := f.do("POST", "/act", nil, ""); w.Code != http.StatusForbidden {
		t.Errorf("missing token: %d", w.Code)
	}
	if w := f.do("POST", "/act", map[string]string{"X-CSRF-Token": "bad"}, ""); w.Code != http.StatusForbidden {
		t.Errorf("bad token: %d", w.Code)
	}
	if w := f.do("POST", "/act", map[string]string{"X-CSRF-Token": tok}, ""); w.Code != http.StatusNoContent {
		t.Errorf("header token: %d", w.Code)
	}
	form := url.Values{"csrf_token": {tok}}.Encode()
	if w := f.do("POST", "/act", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, form); w.Code != http.StatusNoContent {
		t.Errorf("form token: %d", w.Code)
	}
	if w := f.do("POST", "/act", map[string]string{"X-CSRF-Token": tok, "Sec-Fetch-Site": "cross-site"}, ""); w.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", w.Code)
	}
}

func TestPublicRoutes(t *testing.T) {
	f := newFixture(t, false, nil)
	for path, want := range map[string]string{
		"/healthz": "ok", "/readyz": "ready", "/static/htmx.min.js": "htmx",
		"/manifest.webmanifest": "MuniBot", "/sw.js": "munibot-static", "/static/app.css": "body",
	} {
		w := f.do("GET", path, nil, "")
		b, _ := io.ReadAll(w.Body)
		if w.Code != http.StatusOK || !strings.Contains(string(b), want) {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	if w := f.do("GET", "/sw.js", nil, ""); w.Header().Get("Service-Worker-Allowed") != "/" {
		t.Error("missing Service-Worker-Allowed")
	}
}

func TestReadinessFails(t *testing.T) {
	f := newFixture(t, false, nil)
	f.srv.cfg.Readiness = []ReadinessCheck{func(context.Context) error { return errors.New("db down secret") }}
	w := f.do("GET", "/readyz", nil, "")
	if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("got %d %q", w.Code, w.Body)
	}
}

func TestNewRequiresAuth(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error")
	}
}

type pageModule struct{}

func (pageModule) RegisterRoutes(r *Router) {
	r.AddNav(NavItem{Label: "Demo", Path: "/demo"})
	r.HandleFunc("GET /demo", domain.ActionRead, func(w http.ResponseWriter, req *http.Request) {
		r.Render(w, req, http.StatusOK, "layout_home", nil)
	})
}

func TestModuleExtension(t *testing.T) {
	f := newFixture(t, true, nil)
	f.srv.Register(pageModule{})
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	w := f.do("GET", "/demo", nil, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/demo"`) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
