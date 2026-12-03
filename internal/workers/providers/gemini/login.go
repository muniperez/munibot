package gemini

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"

	"github.com/tailscale/hujson"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/loginfile"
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

// keyEnv names API key variables Gemini or its Google libraries may read. A
// launch never receives them unless its own settings select APIKeyAuthType,
// and then only apiKeyEnv.
var keyEnv = []string{apiKeyEnv, "GOOGLE_API_KEY", "GOOGLE_GENAI_API_KEY"}

// maxSeedBytes caps each login file read from the account.
const maxSeedBytes = 64 << 10

// loginFiles are the files of a stored login, in the order they are seeded.
var loginFiles = [...]string{"oauth_creds.json", "google_accounts.json", "settings.json"}

// login is one read of an account's stored login. A launch decides from a
// single snapshot whether it may start, whether it receives the API key and
// what is seeded into its home.
type login struct {
	files    [len(loginFiles)][]byte
	authType string
}

// readLogin reads home/.gemini's login files through descriptors, never
// following a symlink (for .gemini or a file), accepting only regular files
// of at most maxSeedBytes. Missing files are empty.
func readLogin(home string) (login, error) {
	var l login
	dirfd, err := loginfile.OpenDir(home)
	if err != nil {
		return l, err
	}
	defer loginfile.Close(dirfd)
	gfd, ok, err := loginfile.OpenSubdir(dirfd, ".gemini")
	if err != nil || !ok {
		return l, err
	}
	defer loginfile.Close(gfd)
	for i, name := range loginFiles {
		if l.files[i], _, err = loginfile.ReadAt(gfd, name, maxSeedBytes); err != nil {
			return login{}, err
		}
	}
	l.authType, err = selectedAuthType(l.files[2])
	return l, err
}

// selectedAuthType returns security.auth.selectedType from settings.json.
// Gemini settings allow comments and trailing commas, so they are parsed as
// JSONC.
func selectedAuthType(settings []byte) (string, error) {
	if len(settings) == 0 {
		return "", nil
	}
	b, err := hujson.Standardize(settings)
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

// hasRefreshToken reports whether oauth_creds.json holds a refresh token.
func (l login) hasRefreshToken() bool {
	var creds struct {
		RefreshToken string `json:"refresh_token"`
	}
	return json.Unmarshal(l.files[0], &creds) == nil && creds.RefreshToken != ""
}

// blocked reports whether starting the CLI with this login would run
// Gemini's interactive Google sign-in, which writes a URL to stdout and
// reads stdin, corrupting the ACP stream.
func (l login) blocked() bool {
	return l.authType == OAuthAuthType && !l.hasRefreshToken()
}

// usesAPIKey reports whether this login selects the metered API key route.
func (l login) usesAPIKey() bool { return l.authType == APIKeyAuthType }

// stored inspects the login without starting the CLI. Unsupported means
// signed out; Supported means the login is present and must still be
// confirmed.
func (l login) stored() workers.Support {
	switch {
	case l.authType == "", l.blocked():
		return workers.Unsupported
	case l.usesAPIKey() && os.Getenv(apiKeyEnv) == "":
		return workers.Unsupported
	}
	return workers.Supported
}

// seed encodes the login for seedLogin: per file, "<length>\n<bytes>".
func (l login) seed() []byte {
	var b []byte
	for _, f := range l.files {
		b = append(append(strconv.AppendInt(b, int64(len(f)), 10), '\n'), f...)
	}
	return b
}
