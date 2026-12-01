package gemini

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

func TestPromptVerifierUsesIsolatedGeminiAccount(t *testing.T) {
	for _, tt := range []struct {
		name, reply string
		want        workers.Support
	}{
		{"signed in", `echo '{"response":"MUNIBOT_AUTH_OK","error":null}'`, workers.Supported},
		{"JSON error cannot authenticate", `echo '{"response":"MUNIBOT_AUTH_OK","error":{"code":401}}'`, workers.Unknown},
		{"malformed output cannot authenticate", `echo 'MUNIBOT_AUTH_OK'`, workers.Unknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			exe := filepath.Join(home, "gemini")
			t.Setenv("GEMINI_API_KEY", "synthetic-daemon-key")
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/synthetic/daemon-credentials")
			script := `#!/bin/sh
[ "$PWD" -ef "$HOME" ] || exit 2
[ -z "$GEMINI_API_KEY$GOOGLE_APPLICATION_CREDENTIALS" ] || exit 3
[ "$1 $2 $3 $4 $5" = '--approval-mode default --output-format json -p' ] || exit 4
` + tt.reply + "\n"
			if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			got, err := verifyPrompt(t.Context(), homeLauncher{next: workers.LocalLauncher{}, executable: exe, home: home}, 0)
			if got != tt.want || (tt.want == workers.Supported && err != nil) {
				t.Fatalf("authentication = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestPromptVerifierTimeoutIsConfigurable(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "gemini")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nsleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := verifyPrompt(t.Context(), homeLauncher{next: workers.LocalLauncher{}, executable: exe, home: home}, 200*time.Millisecond)
	if got != workers.Unknown || err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("got %q, %v after %v", got, err, time.Since(start))
	}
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
