package console

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/muniperez/munibot/internal/auth/link"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
)

func newLinkFixture(t *testing.T) (*fixture, *link.Service, *portstest.Store) {
	t.Helper()
	f := newFixture(t, true, nil)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	store := portstest.NewStore(nil)
	if err := store.CreateUser(context.Background(), f.user); err != nil {
		t.Fatal(err)
	}
	svc, err := link.New(link.Config{Store: store, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	f.srv.Register(&LinkModule{Links: svc})
	return f, svc, store
}

func TestLinkDiscordCodeFromConsole(t *testing.T) {
	f, svc, store := newLinkFixture(t)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if w := f.do("POST", "/link/discord", form, ""); w.Code != http.StatusForbidden {
		t.Fatalf("without csrf: %d", w.Code)
	}
	body := url.Values{"csrf_token": {f.srv.csrfToken(f.user.ID)}}.Encode()
	w := f.do("POST", "/link/discord", form, body)
	if w.Code != http.StatusOK {
		t.Fatalf("issue: %d %s", w.Code, w.Body)
	}
	code := regexp.MustCompile(`/link code:([0-9A-Z]{4}-[0-9A-Z]{4}-[0-9A-Z]{4})`).FindStringSubmatch(w.Body.String())
	if code == nil {
		t.Fatalf("no code in page: %s", w.Body)
	}
	if strings.Contains(w.Body.String(), "Link GitHub") {
		t.Error("GitHub offered without a client ID")
	}
	id := domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "d1", LoginName: "ada#1"}
	if err := svc.RedeemLinkCode(context.Background(), id, code[1]); err != nil {
		t.Fatal(err)
	}
	p, err := store.PrincipalByExternal(context.Background(), domain.ProviderDiscord, "d1")
	if err != nil || p.UserID != f.user.ID {
		t.Fatalf("principal = %+v, %v", p, err)
	}
	if w := f.do("GET", "/link", nil, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "discord: ada#1") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := f.do("GET", "/link/github/status", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("github status without client ID: %d", w.Code)
	}
}

func TestLinkRateLimitShowsMessage(t *testing.T) {
	f, _, _ := newLinkFixture(t)
	hdr := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	body := url.Values{"csrf_token": {f.srv.csrfToken(f.user.ID)}}.Encode()
	var w = f.do("POST", "/link/discord", hdr, body)
	for i := 0; i < 10 && w.Code == http.StatusOK; i++ {
		w = f.do("POST", "/link/discord", hdr, body)
	}
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "too many link attempts") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestLinkGitHubPendingStatus(t *testing.T) {
	gh := http.NewServeMux()
	gh.HandleFunc("POST /login/device/code", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"device_code":"dev","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","expires_in":900,"interval":60}`))
	})
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	f := newFixture(t, true, nil)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	svc, err := link.New(link.Config{Store: portstest.NewStore(nil), Logger: slog.New(slog.DiscardHandler),
		GitHub: link.GitHubConfig{ClientID: "Iv1.synthetic", WebBaseURL: srv.URL, HTTPClient: srv.Client()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	f.srv.Register(&LinkModule{Links: svc})

	if w := f.do("GET", "/link/github/status", nil, ""); !strings.Contains(w.Body.String(), `action="/link/github"`) {
		t.Fatalf("idle status: %d %s", w.Code, w.Body)
	}
	body := url.Values{"csrf_token": {f.srv.csrfToken(f.user.ID)}}.Encode()
	if w := f.do("POST", "/link/github", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, body); w.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	w := f.do("GET", "/link/github/status", nil, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ABCD-1234") || !strings.Contains(w.Body.String(), `hx-trigger="every 3s"`) {
		t.Fatalf("pending status: %d %s", w.Code, w.Body)
	}
}

type failingPrincipals struct{ *portstest.Store }

func (failingPrincipals) ListPrincipals(context.Context, domain.UserID) ([]domain.Principal, error) {
	return nil, domain.Transient(domain.KindUnavailable, "db_down", "down", nil)
}

type failingStore struct{ *portstest.Store }

func (s failingStore) Principals() ports.PrincipalRepository { return failingPrincipals(s) }

func TestLinkPageFailureIsTerminal(t *testing.T) {
	f := newFixture(t, true, nil)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	store := portstest.NewStore(nil)
	if err := store.CreateUser(context.Background(), f.user); err != nil {
		t.Fatal(err)
	}
	svc, err := link.New(link.Config{Store: failingStore{store}, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	f.srv.Register(&LinkModule{Links: svc, Logger: slog.New(slog.DiscardHandler)})
	body := url.Values{"csrf_token": {f.srv.csrfToken(f.user.ID)}}.Encode()
	hdr := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	// A failing POST renders the page, whose principal lookup also fails.
	if w := f.do("POST", "/link/unlink/not-an-id", hdr, body); w.Code != http.StatusInternalServerError {
		t.Fatalf("got %d", w.Code)
	}
	if w := f.do("GET", "/link", nil, ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("get: %d", w.Code)
	}
}
