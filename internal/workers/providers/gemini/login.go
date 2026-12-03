package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/tailscale/hujson"

	"github.com/muniperez/munibot/internal/workers"
)

// Auth types Gemini CLI 0.71.1 stores in settings.json
// security.auth.selectedType (docs/providers/gemini.md).
const (
	// OAuthAuthType is "Login with Google"; its token is oauth_creds.json.
	OAuthAuthType = "oauth-personal"
	// APIKeyAuthType is the metered Gemini API key route (GEMINI_API_KEY).
	APIKeyAuthType = "gemini-api-key"
)

// apiKeyEnv is the variable Gemini reads for APIKeyAuthType.
const apiKeyEnv = "GEMINI_API_KEY"

// readLoginFile reads home/.gemini/name without following symlinks (neither
// .gemini nor the file may be one) and at most maxSeedBytes. A missing file
// reports false and no error.
func readLoginFile(home, name string) ([]byte, bool, error) {
	dir := filepath.Join(home, ".gemini")
	if fi, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil || !fi.IsDir() {
		return nil, false, errors.New("the account's .gemini is not a directory")
	}
	path := filepath.Join(dir, name)
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !before.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", name, err)
	}
	defer f.Close()
	// The opened file must be the regular file inspected above, not a
	// symlink swapped in between.
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) {
		return nil, false, fmt.Errorf("%s changed while it was opened", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSeedBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", name, err)
	}
	if len(b) > maxSeedBytes {
		return nil, false, fmt.Errorf("%s is over %d bytes", name, maxSeedBytes)
	}
	return b, true, nil
}

// selectedAuthType returns the account's settings.json
// security.auth.selectedType. Gemini settings allow comments and trailing
// commas, so they are parsed as JSONC.
func selectedAuthType(home string) (string, error) {
	b, ok, err := readLoginFile(home, "settings.json")
	if err != nil || !ok {
		return "", err
	}
	b, err = hujson.Standardize(b)
	if err != nil {
		return "", errors.New("settings.json is not valid JSON")
	}
	var s struct {
		Security struct {
			Auth struct {
				SelectedType string `json:"selectedType"`
			} `json:"auth"`
		} `json:"security"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return "", errors.New("settings.json has an unexpected shape")
	}
	return s.Security.Auth.SelectedType, nil
}

// SelectsAPIKey reports whether the account home's Gemini user settings
// select the metered API key route. Serve forwards GEMINI_API_KEY to an
// account only when its own settings opt in; unreadable settings report false.
func SelectsAPIKey(home string) bool {
	t, err := selectedAuthType(home)
	return err == nil && t == APIKeyAuthType
}

// checkStoredLogin inspects the account's stored login on the daemon before
// the CLI is launched. Gemini authenticates the selected type when it starts
// in ACP mode, and a Google login without a usable token falls back to an
// interactive flow that reads stdin, so a launch cannot report signed-out
// accounts reliably. Unsupported means signed out (do not launch); Supported
// means the login is present and must still be confirmed by the CLI.
func checkStoredLogin(home string, env []string) (workers.Support, error) {
	authType, err := selectedAuthType(home)
	if err != nil {
		return workers.Unknown, err
	}
	switch authType {
	case "":
		return workers.Unsupported, nil
	case OAuthAuthType:
		if ok, err := hasRefreshToken(home); !ok {
			return workers.Unsupported, err
		}
	case APIKeyAuthType:
		if !slices.Contains(env, apiKeyEnv) || os.Getenv(apiKeyEnv) == "" {
			return workers.Unsupported, nil
		}
	}
	return workers.Supported, nil
}

// hasRefreshToken reports whether the account's oauth_creds.json holds a
// refresh token.
func hasRefreshToken(home string) (bool, error) {
	b, ok, err := readLoginFile(home, "oauth_creds.json")
	if err != nil || !ok {
		return false, err
	}
	var creds struct {
		RefreshToken string `json:"refresh_token"`
	}
	return json.Unmarshal(b, &creds) == nil && creds.RefreshToken != "", nil
}

// launchBlocked reports whether starting the CLI for this stored login would
// run Gemini's interactive Google sign-in, which writes a URL to stdout and
// reads stdin, corrupting the ACP stream: Login with Google is selected but
// there is no refresh token (or the login cannot be read).
func launchBlocked(home string) bool {
	authType, err := selectedAuthType(home)
	if err != nil {
		return true
	}
	if authType != OAuthAuthType {
		return false
	}
	ok, _ := hasRefreshToken(home)
	return !ok
}
