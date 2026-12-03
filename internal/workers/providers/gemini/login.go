package gemini

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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

// pinnedEnv are variables Gemini 0.71.1 or its Google libraries read for
// credentials or API endpoints. Gemini loads a .env file from the working
// directory (the untrusted checkout) or its parents, but never overrides a
// variable that is already set, so every launch sets each one that it does
// not forward to empty.
var pinnedEnv = []string{
	apiKeyEnv, "GOOGLE_API_KEY", "GOOGLE_GENAI_API_KEY",
	"GOOGLE_APPLICATION_CREDENTIALS", "google_application_credentials", "GOOGLE_CLOUD_ACCESS_TOKEN",
	"GOOGLE_GENAI_USE_GCA", "GOOGLE_GENAI_USE_VERTEXAI", "GEMINI_CLI_USE_COMPUTE_ADC",
	"GOOGLE_GEMINI_BASE_URL", "GOOGLE_VERTEX_BASE_URL",
}

// fingerprintKey keys login fingerprints. It is random per process and held
// only in memory, so a fingerprint reveals nothing about the credentials.
var fingerprintKey = func() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}()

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
	// key is GEMINI_API_KEY as read for this launch, only for APIKeyAuthType.
	key string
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
	if l.authType, err = selectedAuthType(l.files[2]); err != nil {
		return login{}, err
	}
	if l.usesAPIKey() {
		l.key = os.Getenv(apiKeyEnv)
	}
	return l, nil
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
	case l.usesAPIKey() && l.key == "":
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

// fingerprint identifies the credentials a launch was given (auth type, API
// key and login files) with an in-memory HMAC, so a cached sign-in result
// never covers different credentials.
func (l login) fingerprint() string {
	m := hmac.New(sha256.New, fingerprintKey)
	for _, part := range append([][]byte{[]byte(l.authType), []byte(l.key)}, l.files[:]...) {
		_ = binary.Write(m, binary.BigEndian, uint64(len(part)))
		m.Write(part)
	}
	return hex.EncodeToString(m.Sum(nil))
}
