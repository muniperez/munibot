package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Device flow errors returned by Poll.
var (
	ErrDeviceExpired = errors.New("device code expired")
	ErrDeviceDenied  = errors.New("device authorization denied")
)

// DeviceFlow performs the GitHub OAuth device flow, used to link a chat
// identity to a GitHub account. It needs only the app's public client ID.
type DeviceFlow struct {
	ClientID string
	// BaseURL defaults to https://github.com.
	BaseURL string
	HTTP    *http.Client
	// Now overrides the clock (tests).
	Now func() time.Time
}

func (d *DeviceFlow) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// DeviceCode is the user-facing part of a started device flow.
type DeviceCode struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	ExpiresIn       time.Duration
	// ExpiresAt is the absolute expiry, set by Start.
	ExpiresAt time.Time
	Interval  time.Duration
}

// DeviceToken is the user access token obtained after authorization.
// Never log its value.
type DeviceToken struct {
	AccessToken string
	TokenType   string
	Scope       string
}

func (d *DeviceFlow) base() string {
	if d.BaseURL != "" {
		return strings.TrimRight(d.BaseURL, "/")
	}
	return "https://github.com"
}

func (d *DeviceFlow) post(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.base()+path, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := d.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("device flow request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("device flow request: unexpected status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode device flow response: %w", err)
	}
	return nil
}

// Start requests a device and user code. GitHub App device flow does not use
// OAuth scopes; the token carries the app's permissions.
func (d *DeviceFlow) Start(ctx context.Context) (DeviceCode, error) {
	form := url.Values{"client_id": {d.ClientID}}
	var r struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
	}
	if err := d.post(ctx, "/login/device/code", form, &r); err != nil {
		return DeviceCode{}, err
	}
	if r.Error != "" || r.DeviceCode == "" {
		return DeviceCode{}, fmt.Errorf("start device flow: %s", r.Error)
	}
	if r.Interval <= 0 {
		r.Interval = 5
	}
	return DeviceCode{
		DeviceCode:      r.DeviceCode,
		UserCode:        r.UserCode,
		VerificationURI: r.VerificationURI,
		ExpiresIn:       time.Duration(r.ExpiresIn) * time.Second,
		ExpiresAt:       d.now().Add(time.Duration(r.ExpiresIn) * time.Second),
		Interval:        time.Duration(r.Interval) * time.Second,
	}, nil
}

// Poll waits for the user to authorize, honoring the server's interval and
// slow_down requests, until a token, denial, expiry, or ctx cancellation.
func (d *DeviceFlow) Poll(ctx context.Context, code DeviceCode) (DeviceToken, error) {
	interval := code.Interval
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return DeviceToken{}, fmt.Errorf("poll device flow: %w", ctx.Err())
		case <-timer.C:
		}
		if !code.ExpiresAt.IsZero() && !d.now().Before(code.ExpiresAt) {
			return DeviceToken{}, ErrDeviceExpired
		}
		var r struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
			Scope       string `json:"scope"`
			Error       string `json:"error"`
			Interval    int    `json:"interval"`
		}
		form := url.Values{
			"client_id":   {d.ClientID},
			"device_code": {code.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		if err := d.post(ctx, "/login/oauth/access_token", form, &r); err != nil {
			return DeviceToken{}, err
		}
		switch r.Error {
		case "":
			if r.AccessToken == "" {
				return DeviceToken{}, errors.New("poll device flow: empty access token")
			}
			return DeviceToken{AccessToken: r.AccessToken, TokenType: r.TokenType, Scope: r.Scope}, nil
		case "authorization_pending":
		case "slow_down":
			if r.Interval > 0 {
				interval = time.Duration(r.Interval) * time.Second
			} else {
				interval += 5 * time.Second
			}
		case "expired_token":
			return DeviceToken{}, ErrDeviceExpired
		case "access_denied":
			return DeviceToken{}, ErrDeviceDenied
		default:
			return DeviceToken{}, fmt.Errorf("poll device flow: %s", r.Error)
		}
	}
}
