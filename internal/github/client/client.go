// Package client provides a GitHub API client authenticated as a GitHub App
// installation, short-lived scoped installation tokens for git operations,
// rate-limit tracking, and the OAuth device flow used for identity linking.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
)

// lowRemaining is the remaining-request count below which a warning is logged.
const lowRemaining = 50

// Options configures a Client. Credentials are passed explicitly; this package
// does not read configuration or the environment.
type Options struct {
	AppID          int64
	InstallationID int64
	// PrivateKey is the PEM-encoded GitHub App private key.
	PrivateKey []byte
	// BaseURL overrides the API endpoint (for GitHub Enterprise or tests).
	BaseURL string
	// Transport is the base round tripper; defaults to http.DefaultTransport.
	Transport http.RoundTripper
	Logger    *slog.Logger
}

// TokenOptions narrows an installation token. Empty fields mean the
// installation's full access.
type TokenOptions struct {
	Repositories []string
	Permissions  *github.InstallationPermissions
}

// Token is a short-lived installation access token. Never log its value.
type Token struct {
	Value     string
	ExpiresAt time.Time
}

// RateLimit is the last rate-limit state observed from the API.
type RateLimit struct {
	Limit     int
	Remaining int
	Reset     time.Time
	Observed  bool
}

// Client wraps a go-github client authenticated as an app installation.
type Client struct {
	gh    *github.Client
	apps  *github.Client
	opts  Options
	log   *slog.Logger
	mu    sync.Mutex
	limit RateLimit
}

// New builds a Client. It validates the private key but makes no network calls.
func New(opts Options) (*Client, error) {
	if opts.AppID == 0 || opts.InstallationID == 0 {
		return nil, errors.New("github client: app ID and installation ID are required")
	}
	if len(opts.PrivateKey) == 0 {
		return nil, errors.New("github client: private key is required")
	}
	base := opts.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	c := &Client{opts: opts, log: log}

	itr, err := ghinstallation.New(base, opts.AppID, opts.InstallationID, opts.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("github client: installation transport: %w", err)
	}
	atr, err := ghinstallation.NewAppsTransport(base, opts.AppID, opts.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("github client: app transport: %w", err)
	}
	if opts.BaseURL != "" {
		itr.BaseURL = opts.BaseURL
		atr.BaseURL = opts.BaseURL
	}

	urlOpt := github.WithURLs(nil, nil)
	if opts.BaseURL != "" {
		urlOpt = github.WithURLs(&opts.BaseURL, nil)
	}
	// Credentials are injected by the transports on every request, so
	// redirects away from the API origin must never be followed.
	var apiURL *url.URL
	checkRedirect := func(req *http.Request, _ []*http.Request) error {
		if !sameOrigin(req.URL, apiURL) {
			return ErrCrossOriginRedirect
		}
		return nil
	}
	c.gh, err = github.NewClient(github.WithHTTPClient(&http.Client{
		Transport: &rateTransport{base: itr, c: c}, CheckRedirect: checkRedirect}), urlOpt)
	if err != nil {
		return nil, fmt.Errorf("github client: %w", err)
	}
	apiURL, err = url.Parse(c.gh.BaseURL())
	if err != nil {
		return nil, fmt.Errorf("github client: base URL: %w", err)
	}
	c.apps, err = github.NewClient(github.WithHTTPClient(&http.Client{
		Transport: atr, CheckRedirect: checkRedirect}), urlOpt)
	if err != nil {
		return nil, fmt.Errorf("github client: %w", err)
	}
	return c, nil
}

// ErrCrossOriginRedirect is returned when the API redirects to another origin.
var ErrCrossOriginRedirect = errors.New("refusing cross-origin redirect for authenticated request")

// ErrUnscopedToken is returned when a token request lacks explicit repositories
// or permissions.
var ErrUnscopedToken = errors.New("installation token requires explicit repositories and permissions")

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && a.Scheme == b.Scheme && a.Host == b.Host
}

// GitHub returns the installation-authenticated API client.
func (c *Client) GitHub() *github.Client { return c.gh }

// InstallationToken mints a fresh short-lived token scoped to the given
// repositories and permissions, suitable for git over HTTPS. Both must be
// explicit so a token never silently carries the installation's full access.
func (c *Client) InstallationToken(ctx context.Context, o TokenOptions) (Token, error) {
	if len(o.Repositories) == 0 || o.Permissions == nil || reflect.DeepEqual(*o.Permissions, github.InstallationPermissions{}) {
		return Token{}, ErrUnscopedToken
	}
	body := &github.InstallationTokenOptions{Repositories: o.Repositories, Permissions: o.Permissions}
	t, _, err := c.apps.Apps.CreateInstallationToken(ctx, c.opts.InstallationID, body)
	if err != nil {
		return Token{}, fmt.Errorf("create installation token: %w", err)
	}
	tok := Token{Value: t.GetToken(), ExpiresAt: t.GetExpiresAt().Time}
	if tok.Value == "" {
		return Token{}, errors.New("create installation token: empty token in response")
	}
	c.log.Debug("minted installation token", "installation_id", c.opts.InstallationID,
		"repositories", len(o.Repositories), "expires_at", tok.ExpiresAt)
	return tok, nil
}

// RateLimit returns the last observed rate-limit state.
func (c *Client) RateLimit() RateLimit {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit
}

func (c *Client) observe(h http.Header) {
	limit, e1 := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	rem, e2 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, e3 := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if e1 != nil || e2 != nil || e3 != nil {
		return
	}
	c.mu.Lock()
	c.limit = RateLimit{Limit: limit, Remaining: rem, Reset: time.Unix(reset, 0), Observed: true}
	c.mu.Unlock()
	if rem < lowRemaining {
		c.log.Warn("github rate limit low", "remaining", rem, "limit", limit, "reset", time.Unix(reset, 0))
	}
}

type rateTransport struct {
	base http.RoundTripper
	c    *Client
}

func (t *rateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if resp != nil {
		t.c.observe(resp.Header)
	}
	var he *ghinstallation.HTTPError
	if errors.As(err, &he) && he.Response != nil {
		// Token refresh failed; the library leaves the response body open.
		defer he.Response.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(he.Response.Body, 1<<16))
		t.c.observe(he.Response.Header)
		if wait, ok := retryTiming(he.Response); ok {
			return nil, &RateLimitedError{RetryAfter: wait, Err: err}
		}
	}
	return resp, err
}

// RateLimitedError reports a rate-limited token refresh, which go-github
// cannot see because it fails inside the transport.
type RateLimitedError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("github rate limited, retry after %s: %v", e.RetryAfter.Round(time.Second), e.Err)
}

func (e *RateLimitedError) Unwrap() error { return e.Err }

func retryTiming(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			return time.Duration(n) * time.Second, true
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Until(time.Unix(n, 0)), 0), true
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return time.Minute, true
	}
	return 0, false
}

// IsRateLimited reports whether err is a primary or secondary rate-limit
// error and, when known, how long to wait.
func IsRateLimited(err error) (time.Duration, bool) {
	var rle *RateLimitedError
	if errors.As(err, &rle) {
		return rle.RetryAfter, true
	}
	var rl *github.RateLimitError
	if errors.As(err, &rl) {
		return time.Until(rl.Rate.Reset.Time), true
	}
	var ab *github.AbuseRateLimitError
	if errors.As(err, &ab) {
		if ab.RetryAfter != nil {
			return *ab.RetryAfter, true
		}
		return time.Minute, true
	}
	return 0, false
}
