package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
)

const (
	oauthSettings  = `{"security":{"auth":{"selectedType":"oauth-personal"}}}`
	apiKeySettings = `{"security":{"auth":{"selectedType":"gemini-api-key"}}}`
	signedInCreds  = `{"refresh_token":"synthetic-refresh"}`
)

func oauthLogin() *login {
	l := login{authType: OAuthAuthType}
	l.files[0] = []byte(signedInCreds)
	return &l
}

// writeLogin creates home/.gemini with the given files.
func writeLogin(t *testing.T, home string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func statusClient(t *testing.T, status int, seen *[]string) *http.Client {
	return &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		*seen = append(*seen, r.URL.Host)
		if r.Header.Get("x-goog-api-key") != "synthetic-key" || r.Method != http.MethodGet || strings.Contains(r.URL.String(), "synthetic-key") {
			t.Errorf("unexpected key check request: %s %s", r.Method, r.URL)
		}
		h := http.Header{}
		if status == http.StatusFound {
			h.Set("Location", "https://elsewhere.example/")
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	})}
}

func TestSignInUsesTheProbedConnection(t *testing.T) {
	for _, tt := range []struct {
		name    string
		err     error
		want    workers.Support
		wantErr bool
	}{
		{"signed in", nil, workers.Supported, false},
		{"signed out", acpsdk.NewAuthRequired(nil), workers.Unsupported, false},
		{"session error", acpsdk.NewInternalError(map[string]any{"detail": "synthetic-secret"}), workers.Unknown, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			in := acp.ProbeInput{NewSession: func(context.Context) error { calls++; return tt.err }}
			got, err := signIn(t.Context(), in, oauthLogin(), http.DefaultClient)
			if got != tt.want || (err != nil) != tt.wantErr || calls != 1 {
				t.Fatalf("signIn = %q, %v after %d sessions", got, err, calls)
			}
			if err != nil && strings.Contains(err.Error(), "synthetic-secret") {
				t.Fatal("agent error text leaked")
			}
		})
	}
	if got, err := signIn(t.Context(), acp.ProbeInput{}, oauthLogin(), http.DefaultClient); got != workers.Unknown || err == nil {
		t.Fatalf("without a connection: %q, %v", got, err)
	}
	// No login source: never ask the CLI, which could find its own key.
	calls := 0
	in := acp.ProbeInput{NewSession: func(context.Context) error { calls++; return nil }}
	if got, err := signIn(t.Context(), in, nil, http.DefaultClient); got != workers.Unsupported || err != nil || calls != 0 {
		t.Fatalf("without a login: %q, %v after %d sessions", got, err, calls)
	}
}

func TestSignInValidatesAPIKeyBeforeTheSession(t *testing.T) {
	t.Setenv(apiKeyEnv, "synthetic-key")
	home := t.TempDir()
	writeLogin(t, home, map[string]string{"settings.json": apiKeySettings})
	for _, tt := range []struct {
		status   int
		want     workers.Support
		sessions int
	}{
		{http.StatusOK, workers.Supported, 1},
		{http.StatusBadRequest, workers.Unsupported, 0},
		{http.StatusForbidden, workers.Unsupported, 0},
		{http.StatusInternalServerError, workers.Unknown, 0},
		{http.StatusFound, workers.Unknown, 0},
	} {
		var seen []string
		sessions := 0
		in := acp.ProbeInput{NewSession: func(context.Context) error { sessions++; return nil }}
		l, err := readLogin(home)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := signIn(t.Context(), in, &l, statusClient(t, tt.status, &seen))
		if got != tt.want || sessions != tt.sessions {
			t.Errorf("status %d: signIn = %q after %d sessions", tt.status, got, sessions)
		}
		if !slices.Equal(seen, []string{"generativelanguage.googleapis.com"}) {
			t.Errorf("status %d: requests went to %v", tt.status, seen)
		}
	}
}

func TestStoredLogin(t *testing.T) {
	t.Setenv(apiKeyEnv, "synthetic-key")
	for _, tt := range []struct {
		name     string
		files    map[string]string
		noKey    bool
		want     workers.Support
		wantRead bool
	}{
		{name: "no login", want: workers.Unsupported},
		{name: "no selected type", files: map[string]string{"settings.json": `{}`, "oauth_creds.json": signedInCreds}, want: workers.Unsupported},
		{name: "oauth without token", files: map[string]string{"settings.json": oauthSettings}, want: workers.Unsupported},
		{name: "oauth without refresh token", files: map[string]string{"settings.json": oauthSettings, "oauth_creds.json": `{"access_token":"a"}`}, want: workers.Unsupported},
		{name: "oauth signed in", files: map[string]string{"settings.json": oauthSettings, "oauth_creds.json": signedInCreds}, want: workers.Supported},
		{name: "settings with comments", files: map[string]string{"settings.json": "// c\n{\"security\":{\"auth\":{\"selectedType\":\"gemini-api-key\",},},}", "oauth_creds.json": signedInCreds}, want: workers.Supported},
		{name: "api key unset", files: map[string]string{"settings.json": apiKeySettings}, noKey: true, want: workers.Unsupported},
		{name: "malformed settings", files: map[string]string{"settings.json": `{`}, wantRead: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.noKey {
				t.Setenv(apiKeyEnv, "")
			}
			home := t.TempDir()
			if tt.files != nil {
				writeLogin(t, home, tt.files)
			}
			l, err := readLogin(home)
			if (err != nil) != tt.wantRead {
				t.Fatalf("readLogin error = %v", err)
			}
			if err == nil && l.stored() != tt.want {
				t.Fatalf("stored = %v, want %v", l.stored(), tt.want)
			}
		})
	}
}

// launch starts one launch for settings and returns what the CLI was given.
func launch(t *testing.T, home, settings string, requested []string) (workers.LaunchRequest, error) {
	t.Helper()
	writeLogin(t, home, map[string]string{"settings.json": settings, "oauth_creds.json": signedInCreds})
	peer := acptest.New(acptest.Options{})
	l := homeLauncher{next: peer, executable: "/opt/gemini", home: "/h", loginHome: home}
	p, err := l.Start(t.Context(), workers.LaunchRequest{Executable: "/opt/gemini", WorkingDir: "/w", EnvAllowlist: requested})
	if err != nil {
		return workers.LaunchRequest{}, err
	}
	_ = p.Stdin().Close()
	_ = p.Kill()
	_ = p.Wait()
	return peer.Launches()[0], nil
}

func TestAPIKeyIsForwardedPerLaunchFromItsSettings(t *testing.T) {
	t.Setenv(apiKeyEnv, "synthetic-key")
	home := t.TempDir()
	requested := []string{"PATH", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENAI_API_KEY"}
	r, err := launch(t, home, apiKeySettings, requested)
	if err != nil || !slices.Equal(r.EnvAllowlist, []string{"PATH", "GEMINI_API_KEY"}) ||
		slices.Contains(r.Args, "GEMINI_API_KEY=") || !slices.Contains(r.Args, "GOOGLE_API_KEY=") {
		t.Fatalf("api key settings: %v, %+v", err, r)
	}
	// The same home stops forwarding the key once settings change back, and
	// pins it empty so a checkout's .env cannot supply one.
	r, err = launch(t, home, oauthSettings, requested)
	if err != nil || !slices.Equal(r.EnvAllowlist, []string{"PATH"}) || !slices.Contains(r.Args, "GEMINI_API_KEY=") {
		t.Fatalf("oauth settings: %v, %+v", err, r)
	}
	t.Setenv(apiKeyEnv, "")
	if _, err := launch(t, home, apiKeySettings, requested); !errors.Is(err, workers.ErrAuthenticationRequired) {
		t.Fatalf("api key unset: %v", err)
	}
	if got := withoutKeys(requested); !slices.Equal(got, []string{"PATH"}) {
		t.Fatalf("without a login home: env = %v", got)
	}
}

// seedRun launches a fake CLI through the seeding launcher on the host and
// returns the files it finds in $HOME/.gemini.
func seedRun(t *testing.T, loginHome string, disposable bool) (string, string, error) {
	t.Helper()
	home := t.TempDir()
	exe := filepath.Join(t.TempDir(), "gemini")
	script := "#!/bin/sh\nprintf 'home=%s\\n' \"$HOME\"; cd \"$HOME/.gemini\" && for f in *; do printf '%s=%s;' \"$f\" \"$(cat \"$f\")\"; done\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := homeLauncher{next: workers.LocalLauncher{}, executable: exe, home: home, loginHome: loginHome, seed: true, disposable: disposable}
	p, err := l.Start(t.Context(), workers.LaunchRequest{Executable: exe, WorkingDir: home, EnvAllowlist: []string{"PATH"}})
	if err != nil {
		return "", "", err
	}
	_ = p.Stdin().Close()
	go func() { _, _ = io.Copy(io.Discard, p.Stderr()) }()
	out, _ := io.ReadAll(p.Stdout())
	used, files, _ := strings.Cut(string(out), "\n")
	return strings.TrimPrefix(used, "home="), files, p.Wait()
}

func TestSeedLoginCopiesStoredLoginIntoWritableHome(t *testing.T) {
	login := t.TempDir()
	writeLogin(t, login, map[string]string{"oauth_creds.json": signedInCreds, "google_accounts.json": "synthetic-accounts", "settings.json": oauthSettings, "other.json": "ignored"})
	for _, disposable := range []bool{false, true} {
		used, files, err := seedRun(t, login, disposable)
		if err != nil {
			t.Fatalf("launch: %v", err)
		}
		if files != "google_accounts.json=synthetic-accounts;oauth_creds.json="+signedInCreds+";settings.json="+oauthSettings+";" {
			t.Fatalf("seeded home = %q", files)
		}
		if _, err := os.Stat(used); disposable && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("disposable home %s was not removed: %v", used, err)
		}
	}
}

func TestSeedLoginRefusesUnsafeFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(outside, []byte(signedInCreds), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, setup := range map[string]func(t *testing.T, dir string){
		"symlinked file": func(t *testing.T, dir string) {
			if err := os.Symlink(outside, filepath.Join(dir, "oauth_creds.json")); err != nil {
				t.Fatal(err)
			}
		},
		"oversized file": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "google_accounts.json"), make([]byte, maxSeedBytes+1), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, dir string) {
			if err := syscall.Mkfifo(filepath.Join(dir, "google_accounts.json"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			login := t.TempDir()
			writeLogin(t, login, map[string]string{"settings.json": oauthSettings})
			setup(t, filepath.Join(login, ".gemini"))
			if _, files, err := seedRun(t, login, false); err == nil {
				t.Fatalf("unsafe login was seeded: %q", files)
			}
		})
	}
	t.Run("symlinked directory", func(t *testing.T) {
		real := t.TempDir()
		writeLogin(t, real, map[string]string{"settings.json": oauthSettings, "oauth_creds.json": signedInCreds})
		login := t.TempDir()
		if err := os.Symlink(filepath.Join(real, ".gemini"), filepath.Join(login, ".gemini")); err != nil {
			t.Fatal(err)
		}
		if _, files, err := seedRun(t, login, false); err == nil {
			t.Fatalf("symlinked .gemini was seeded: %q", files)
		}
	})
}

func TestAuthProbeCachesPositiveResultOnly(t *testing.T) {
	now := time.Unix(1000, 0)
	cache := acp.NewAuthCache(0, func() time.Time { return now })
	calls := 0
	result := workers.Supported
	p := probe(func(context.Context, acp.ProbeInput, *login) (workers.Support, error) {
		calls++
		return result, nil
	}, cache, "acct")
	in := acp.ProbeInput{CredentialRef: "acct", Initialize: acp.InitializeInfo{AgentVersion: "1.0.0"}}
	for range 2 {
		if r, err := p(t.Context(), in); err != nil || r.Authentication != workers.Supported {
			t.Fatalf("probe = %+v, %v", r, err)
		}
	}
	if calls != 1 {
		t.Fatalf("auth checks = %d, want 1", calls)
	}
	cache.Invalidate("acct")
	result = workers.Unknown
	for range 2 {
		if r, _ := p(t.Context(), in); r.Authentication != workers.Unknown {
			t.Fatalf("authentication = %q", r.Authentication)
		}
	}
	if calls != 3 {
		t.Fatalf("auth checks = %d, want 3 (unknown is not cached)", calls)
	}
}

// TestAuthProbeCacheIsBoundToLaunchCredentials: a cached result covers only
// the auth type, API key and login files of the launch that was checked.
func TestAuthProbeCacheIsBoundToLaunchCredentials(t *testing.T) {
	cache := acp.NewAuthCache(0, nil)
	var seen []*login
	p := probe(func(_ context.Context, _ acp.ProbeInput, l *login) (workers.Support, error) {
		seen = append(seen, l)
		return workers.Supported, nil
	}, cache, "acct")
	keyLogin := func(key string) *login {
		l := login{authType: APIKeyAuthType, key: key}
		l.files[2] = []byte(apiKeySettings)
		return &l
	}
	launches := []*login{oauthLogin(), oauthLogin(), keyLogin("synthetic-a"), keyLogin("synthetic-a"), keyLogin("synthetic-b"), oauthLogin()}
	for _, l := range launches {
		in := acp.ProbeInput{CredentialRef: "acct", Initialize: acp.InitializeInfo{AgentVersion: "1.0.0"}, Process: &launched{login: l}}
		if r, err := p(t.Context(), in); err != nil || r.Authentication != workers.Supported {
			t.Fatalf("probe = %+v, %v", r, err)
		}
	}
	// Each new credential set is checked once, against its own snapshot.
	if len(seen) != 3 || seen[0] != launches[0] || seen[1] != launches[2] || seen[2] != launches[4] {
		t.Fatalf("checked %d launches: %v", len(seen), seen)
	}
	if fp := launches[2].fingerprint(); strings.Contains(fp, "synthetic") || fp == launches[4].fingerprint() {
		t.Fatal("fingerprint leaks or ignores the key")
	}
}
