package gemini

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
	"github.com/muniperez/munibot/internal/workers/acp/acptest"
)

func TestSessionVerifierUsesACPSessionCreation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		opts    acptest.Options
		want    workers.Support
		wantErr bool
	}{
		{"signed in", acptest.Options{AgentVersion: "0.71.1"}, workers.Supported, false},
		{"signed out", acptest.Options{AgentVersion: "0.71.1", NewSessionError: acpsdk.NewAuthRequired(nil)}, workers.Unsupported, false},
		{"session error", acptest.Options{AgentVersion: "0.71.1", NewSessionError: acpsdk.NewInternalError(nil)}, workers.Unknown, true},
		{"invalid protocol", acptest.Options{InitializeGarbage: true}, workers.Unknown, true},
		{"missing CLI", acptest.Options{Missing: true}, workers.Unknown, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			peer := acptest.New(tt.opts)
			l := homeLauncher{next: peer, executable: "/opt/gemini", home: "/home/acct"}
			got, err := verifySession(t.Context(), l, "/work", []string{"PATH", "GEMINI_API_KEY"}, 2*time.Second)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Fatalf("verifySession = %q, %v; want %q (error %t)", got, err, tt.want, tt.wantErr)
			}
			for _, r := range peer.Launches() {
				want := []string{"HOME=/home/acct", "NO_BROWSER=true", "/opt/gemini", "--approval-mode", "default", "--acp"}
				if r.Executable != envCommand || !slices.Equal(r.Args, want) || r.WorkingDir != "/work" ||
					!slices.Equal(r.EnvAllowlist, []string{"PATH", "GEMINI_API_KEY"}) {
					t.Fatalf("launch = %+v", r)
				}
			}
			deadline := time.Now().Add(2 * time.Second)
			for peer.Live() != 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if peer.Live() != 0 {
				t.Fatal("sign-in check left the CLI running")
			}
		})
	}
}

func TestSessionVerifierTimesOut(t *testing.T) {
	peer := acptest.New(acptest.Options{InitializeHang: true})
	start := time.Now()
	got, err := verifySession(t.Context(), homeLauncher{next: peer, executable: "/opt/gemini", home: "/h"}, "/w", nil, 200*time.Millisecond)
	if got != workers.Unknown || err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("got %q, %v after %v", got, err, time.Since(start))
	}
}

// seedRun launches a fake CLI through the seeding launcher on the host and
// returns the files it finds in $HOME/.gemini.
func seedRun(t *testing.T, cred string) (string, error) {
	t.Helper()
	home := t.TempDir()
	exe := filepath.Join(t.TempDir(), "gemini")
	script := "#!/bin/sh\ncd \"$HOME/.gemini\" && for f in *; do printf '%s=%s;' \"$f\" \"$(cat \"$f\")\"; done\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := homeLauncher{next: workers.LocalLauncher{}, executable: exe, home: home, credDir: cred}
	p, err := l.Start(t.Context(), workers.LaunchRequest{Executable: exe, WorkingDir: home, EnvAllowlist: []string{"PATH"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Stdin().Close()
	go func() { _, _ = io.Copy(io.Discard, p.Stderr()) }()
	out, _ := io.ReadAll(p.Stdout())
	return string(out), p.Wait()
}

func TestSeedLoginCopiesStoredLoginIntoWritableHome(t *testing.T) {
	cred := t.TempDir()
	dir := filepath.Join(cred, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	for name, data := range map[string]string{"oauth_creds.json": "synthetic-oauth", "google_accounts.json": "synthetic-accounts", "other.json": "ignored"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "settings.json")); err != nil {
		t.Fatal(err)
	}
	out, err := seedRun(t, cred)
	if err != nil {
		t.Fatalf("launch: %v (%s)", err, out)
	}
	if out != "google_accounts.json=synthetic-accounts;oauth_creds.json=synthetic-oauth;" {
		t.Fatalf("seeded home = %q", out)
	}
}

func TestSeedLoginRefusesOversizedFiles(t *testing.T) {
	cred := t.TempDir()
	dir := filepath.Join(cred, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "oauth_creds.json"), make([]byte, maxSeedBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := seedRun(t, cred); err == nil {
		t.Fatalf("oversized login was seeded: %q", out)
	}
}

func TestSeedLoginRefusesSymlinkedDirectory(t *testing.T) {
	real := t.TempDir()
	if err := os.WriteFile(filepath.Join(real, "oauth_creds.json"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cred := t.TempDir()
	if err := os.Symlink(real, filepath.Join(cred, ".gemini")); err != nil {
		t.Fatal(err)
	}
	if out, err := seedRun(t, cred); err != nil || strings.Contains(out, "oauth_creds") {
		t.Fatalf("symlinked credential directory: %q, %v", out, err)
	}
}

func TestSelectsAPIKey(t *testing.T) {
	for _, tt := range []struct {
		settings string
		want     bool
	}{
		{`{"security":{"auth":{"selectedType":"gemini-api-key"}}}`, true},
		{`{"security":{"auth":{"selectedType":"oauth-personal"}}}`, false},
		{`// comment` + "\n" + `{"security":{"auth":{"selectedType":"gemini-api-key",},},}`, true},
		{`{"security":`, false},
		{"", false},
	} {
		home := t.TempDir()
		if tt.settings != "" {
			if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".gemini", "settings.json"), []byte(tt.settings), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := SelectsAPIKey(home); got != tt.want {
			t.Errorf("SelectsAPIKey(%q) = %t", tt.settings, got)
		}
	}
}

func TestCheckStoredLogin(t *testing.T) {
	const oauth = `{"security":{"auth":{"selectedType":"oauth-personal"}}}`
	const apiKey = `{"security":{"auth":{"selectedType":"gemini-api-key"}}}`
	t.Setenv(apiKeyEnv, "synthetic-key")
	for _, tt := range []struct {
		name     string
		settings string
		creds    string
		env      []string
		want     workers.Support
	}{
		{name: "no settings", want: workers.Unsupported},
		{name: "no selected type", settings: `{}`, creds: `{"refresh_token":"r"}`, want: workers.Unsupported},
		{name: "oauth without token", settings: oauth, want: workers.Unsupported},
		{name: "oauth without refresh token", settings: oauth, creds: `{"access_token":"a"}`, want: workers.Unsupported},
		{name: "oauth signed in", settings: oauth, creds: `{"refresh_token":"r"}`, want: workers.Supported},
		{name: "api key not forwarded", settings: apiKey, env: []string{"PATH"}, want: workers.Unsupported},
		{name: "api key forwarded", settings: apiKey, env: []string{"PATH", apiKeyEnv}, want: workers.Supported},
		{name: "malformed settings", settings: `{`, want: workers.Unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, ".gemini")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{"settings.json": tt.settings, "oauth_creds.json": tt.creds} {
				if body != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got, _ := checkStoredLogin(home, tt.env); got != tt.want {
				t.Fatalf("checkStoredLogin = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("symlinked token", func(t *testing.T) {
		home, other := t.TempDir(), t.TempDir()
		dir := filepath.Join(home, ".gemini")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(oauth), 0o600); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(other, "creds.json")
		if err := os.WriteFile(target, []byte(`{"refresh_token":"r"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "oauth_creds.json")); err != nil {
			t.Fatal(err)
		}
		if got, _ := checkStoredLogin(home, nil); got == workers.Supported {
			t.Fatal("symlinked token was accepted")
		}
	})
}

func TestAuthProbeCachesPositiveResultOnly(t *testing.T) {
	now := time.Unix(1000, 0)
	cache := acp.NewAuthCache(0, func() time.Time { return now })
	calls := 0
	result := workers.Supported
	p := probe(Config{AuthCheck: func(context.Context, workers.CredentialRef) (workers.Support, error) {
		calls++
		return result, nil
	}}, cache, "acct")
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
