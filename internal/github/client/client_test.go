package client

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"github.com/google/go-github/v93/github"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

func newTestClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Options{AppID: 1, InstallationID: 2, PrivateKey: testKey(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Options{AppID: 1, InstallationID: 2}); err == nil {
		t.Fatal("expected error for missing key")
	}
	if _, err := New(Options{AppID: 1, InstallationID: 2, PrivateKey: []byte("junk")}); err == nil {
		t.Fatal("expected error for bad key")
	}
}

func TestInstallationTokenScoped(t *testing.T) {
	var gotBody map[string]any
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/2/access_tokens" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("unexpected request %s authed=%t", r.URL.Path, r.Header.Get("Authorization") != "")
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_fake","expires_at":"2030-01-01T00:00:00Z"}`))
	}))
	perm := &github.InstallationPermissions{Contents: github.Ptr("write")}
	tok, err := c.InstallationToken(context.Background(), TokenOptions{Repositories: []string{"munibot"}, Permissions: perm})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != "ghs_fake" || tok.ExpiresAt.Year() != 2030 {
		t.Fatalf("unexpected token %+v", tok)
	}
	if repos, _ := gotBody["repositories"].([]any); len(repos) != 1 || repos[0] != "munibot" {
		t.Fatalf("token not scoped: %v", gotBody)
	}
}

func TestRateLimitObservedAndDetected(t *testing.T) {
	var calls atomic.Int32
	reset := time.Now().Add(time.Hour).Unix()
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_fake","expires_at":"2030-01-01T00:00:00Z"}`))
			return
		}
		calls.Add(1)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", itoa(reset))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	_, _, err := c.GitHub().Repositories.Get(context.Background(), "o", "r")
	wait, ok := IsRateLimited(err)
	if !ok || wait <= 0 {
		t.Fatalf("expected rate limit error, got %v", err)
	}
	if rl := c.RateLimit(); !rl.Observed || rl.Remaining != 0 || rl.Limit != 5000 {
		t.Fatalf("unexpected rate limit %+v", rl)
	}
	if IsRateLimitedErr(errors.New("other")) {
		t.Fatal("unrelated error flagged")
	}
}

func itoa(i int64) string { b, _ := json.Marshal(i); return string(b) }

func IsRateLimitedErr(err error) bool { _, ok := IsRateLimited(err); return ok }

func TestDeviceFlow(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/login/device/code":
			if r.Form.Get("client_id") != "cid" || r.Form.Has("scope") {
				t.Errorf("bad start form %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"ABCD-1234","verification_uri":"https://example.test/device","expires_in":900,"interval":1}`))
		case "/login/oauth/access_token":
			if polls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"error":"authorization_pending"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"gho_fake","token_type":"bearer","scope":"read:user"}`))
		}
	}))
	defer srv.Close()
	d := &DeviceFlow{ClientID: "cid", BaseURL: srv.URL}
	code, err := d.Start(context.Background())
	if err != nil || code.UserCode != "ABCD-1234" {
		t.Fatalf("start: %+v %v", code, err)
	}
	code.Interval = 10 * time.Millisecond
	tok, err := d.Poll(context.Background(), code)
	if err != nil || tok.AccessToken != "gho_fake" || polls.Load() != 2 {
		t.Fatalf("poll: %+v %v polls=%d", tok, err, polls.Load())
	}
}

func TestInstallationTokenRequiresScope(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("no request expected")
	}))
	perm := &github.InstallationPermissions{Contents: github.Ptr("read")}
	for _, o := range []TokenOptions{
		{},
		{Repositories: []string{"r"}},
		{Permissions: perm},
		{Repositories: []string{"r"}, Permissions: &github.InstallationPermissions{}},
	} {
		if _, err := c.InstallationToken(context.Background(), o); !errors.Is(err, ErrUnscopedToken) {
			t.Fatalf("got %v for %+v", err, o)
		}
	}
}

func TestCrossOriginRedirectRefused(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(true)
	}))
	defer other.Close()
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_fake","expires_at":"2030-01-01T00:00:00Z"}`))
			return
		}
		http.Redirect(w, r, other.URL+"/x", http.StatusFound)
	}))
	_, _, err := c.GitHub().Repositories.Get(context.Background(), "o", "r")
	if !errors.Is(err, ErrCrossOriginRedirect) || leaked.Load() {
		t.Fatalf("err=%v leaked=%v", err, leaked.Load())
	}
}

func TestTokenRefreshRateLimited(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"secondary rate limit"}`))
	}))
	_, _, err := c.GitHub().Repositories.Get(context.Background(), "o", "r")
	wait, ok := IsRateLimited(err)
	if !ok || wait != 30*time.Second {
		t.Fatalf("wait=%v ok=%v err=%v", wait, ok, err)
	}
}

func TestDeviceFlowExpired(t *testing.T) {
	now := time.Now()
	d := &DeviceFlow{ClientID: "cid", Now: func() time.Time { return now.Add(time.Hour) }}
	_, err := d.Poll(context.Background(), DeviceCode{Interval: time.Millisecond, ExpiresAt: now})
	if !errors.Is(err, ErrDeviceExpired) {
		t.Fatalf("got %v", err)
	}
}

func TestDeviceFlowDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"access_denied"}`))
	}))
	defer srv.Close()
	d := &DeviceFlow{ClientID: "cid", BaseURL: srv.URL}
	_, err := d.Poll(context.Background(), DeviceCode{DeviceCode: "dc", Interval: time.Millisecond})
	if !errors.Is(err, ErrDeviceDenied) {
		t.Fatalf("got %v", err)
	}
}
