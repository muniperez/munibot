package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/acp"
)

// DefaultProbeTimeout bounds the sign-in check. A cold CLI start can be slow,
// so it is longer than a warm run needs.
const DefaultProbeTimeout = 25 * time.Second

// authRequiredCode is ACP's auth_required error. Gemini CLI returns it from
// session/new when no auth type is selected in settings.json or the selected
// credentials fail to load (docs/providers/gemini.md).
const authRequiredCode = -32000

// apiKeyCheckURL lists models, which needs a valid key but generates nothing.
const apiKeyCheckURL = "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1"

// signIn positively checks the account on the probed launch, against the
// login snapshot that launch was given. A launch without one has no
// operator-configured login and fails closed: Gemini could otherwise sign
// in with credentials it found itself. A signed-out login never reaches
// session/new; an API key is validated with Google (Gemini 0.71.1 only
// checks that it is non-empty). Then session/new runs on the launch's own
// ACP connection, where Gemini loads the selected credentials. Start reuses
// that session, so no second process is started and nothing is torn down.
// No prompt is sent.
func signIn(ctx context.Context, in acp.ProbeInput, l *login, client *http.Client) (workers.Support, error) {
	if l == nil {
		return workers.Unsupported, nil
	}
	if s := l.stored(); s != workers.Supported {
		return s, nil
	}
	if l.usesAPIKey() {
		if s, err := validateAPIKey(ctx, client, l.key); s != workers.Supported {
			return s, err
		}
	}
	if in.NewSession == nil {
		return workers.Unknown, errors.New("Gemini sign-in check: no ACP connection")
	}
	err := in.NewSession(ctx)
	var re *acpsdk.RequestError
	switch {
	case err == nil:
		return workers.Supported, nil
	case errors.As(err, &re) && re.Code == authRequiredCode:
		return workers.Unsupported, nil
	}
	// Agent errors are never wrapped: their text is untrusted.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return workers.Unknown, errors.Join(errors.New("Gemini sign-in check: ACP session/new failed"), ctxErr)
	}
	return workers.Unknown, errors.New("Gemini sign-in check: ACP session/new failed")
}

// validateAPIKey asks the Gemini API to list models with the key. A rejected
// key is signed out; anything but success is inconclusive. The key is sent
// only in a header, never followed through a redirect, and never logged.
func validateAPIKey(ctx context.Context, client *http.Client, key string) (workers.Support, error) {
	if key == "" {
		return workers.Unsupported, nil
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiKeyCheckURL, nil)
	if err != nil {
		return workers.Unknown, errors.New("Gemini API key check could not be built")
	}
	req.Header.Set("x-goog-api-key", key)
	resp, err := c.Do(req)
	if err != nil {
		return workers.Unknown, errors.New("Gemini API key check failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
		return workers.Supported, nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return workers.Unsupported, nil
	}
	return workers.Unknown, errors.New("Gemini API key check: unexpected status " + strconv.Itoa(resp.StatusCode))
}
