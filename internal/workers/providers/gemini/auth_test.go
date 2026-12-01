package gemini

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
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
			got, err := verifyPrompt(t.Context(), homeLauncher{next: workers.LocalLauncher{}, executable: exe, home: home})
			if got != tt.want || (tt.want == workers.Supported && err != nil) {
				t.Fatalf("authentication = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
