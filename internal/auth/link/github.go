package link

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"golang.org/x/oauth2"

	"github.com/muniperez/munibot/internal/domain"
)

// GitHubStatus is the state of a user's GitHub device flow.
type GitHubStatus string

// GitHub device flow states.
const (
	GitHubNone    GitHubStatus = ""
	GitHubPending GitHubStatus = "pending"
	GitHubLinked  GitHubStatus = "linked"
	GitHubDenied  GitHubStatus = "denied"
	GitHubExpired GitHubStatus = "expired"
	// GitHubRefused: the GitHub account is already bound to another user.
	GitHubRefused GitHubStatus = "refused"
	GitHubFailed  GitHubStatus = "failed"
)

// GitHubState is what the console shows for a device flow. It never contains
// the device code or access token.
type GitHubState struct {
	Status          GitHubStatus
	UserCode        string
	VerificationURI string
	ExpiresAt       time.Time
	// Login is display-only; the principal is keyed by the numeric user ID.
	Login string
}

// maxDeviceLifetime caps a device flow (GitHub issues 15-minute codes).
const maxDeviceLifetime = 15 * time.Minute

type deviceLink struct {
	state GitHubState
	done  chan struct{}
}

type githubFlow struct {
	oauth oauth2.Config
	api   string
	hc    *http.Client
}

func newGitHubFlow(cfg GitHubConfig) *githubFlow {
	web := strings.TrimRight(cfg.WebBaseURL, "/")
	if web == "" {
		web = "https://github.com"
	}
	apiBase := cfg.APIBaseURL
	if apiBase == "" {
		apiBase = "https://api.github.com/"
	}
	if !strings.HasSuffix(apiBase, "/") {
		apiBase += "/"
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &githubFlow{
		oauth: oauth2.Config{
			ClientID: cfg.ClientID,
			Endpoint: oauth2.Endpoint{
				DeviceAuthURL: web + "/login/device/code",
				TokenURL:      web + "/login/oauth/access_token",
				AuthStyle:     oauth2.AuthStyleInParams,
			},
		},
		api: apiBase,
		hc:  hc,
	}
}

func (g *githubFlow) ctx(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, g.hc)
}

// StartGitHub starts a device flow for actor, or returns the one already
// pending. Completion is asynchronous; poll [Service.GitHubStatus].
func (s *Service) StartGitHub(ctx context.Context, actor domain.Actor) (GitHubState, error) {
	if s.gh == nil {
		return GitHubState{}, ErrGitHubOff
	}
	if err := actor.Validate(); err != nil {
		return GitHubState{}, err
	}
	if st := s.GitHubStatus(actor.UserID); st.Status == GitHubPending {
		return st, nil
	}
	if !s.githubLimits.allow(actor.UserID.String()) {
		return GitHubState{}, ErrRateLimited
	}
	da, err := s.gh.oauth.DeviceAuth(s.gh.ctx(ctx))
	if err != nil {
		return GitHubState{}, domain.Transient(domain.KindUnavailable, "github_unavailable", "GitHub is unavailable", err)
	}
	// Hard deadline: never poll past the server's expiry or maxDeviceLifetime,
	// whichever is first, even if expires_in is missing or excessive.
	if limit := time.Now().Add(maxDeviceLifetime); da.Expiry.IsZero() || da.Expiry.After(limit) {
		da.Expiry = limit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := s.pending[actor.UserID]; ok && dl.state.Status == GitHubPending {
		return dl.state, nil // a concurrent start won
	}
	if s.closed {
		return GitHubState{}, domain.Transient(domain.KindUnavailable, "link_closed", "linking is shutting down", nil)
	}
	dl := &deviceLink{
		state: GitHubState{Status: GitHubPending, UserCode: da.UserCode, VerificationURI: da.VerificationURI, ExpiresAt: da.Expiry},
		done:  make(chan struct{}),
	}
	s.pending[actor.UserID] = dl
	s.wg.Add(1)
	go s.runGitHub(actor, da, dl)
	return dl.state, nil
}

// GitHubStatus returns the user's latest device flow state.
func (s *Service) GitHubStatus(user domain.UserID) GitHubState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dl, ok := s.pending[user]; ok {
		return dl.state
	}
	return GitHubState{}
}

func (s *Service) runGitHub(actor domain.Actor, da *oauth2.DeviceAuthResponse, dl *deviceLink) {
	defer s.wg.Done()
	defer close(dl.done)
	ctx, cancel := context.WithDeadline(s.gh.ctx(s.ctx), da.Expiry.Add(time.Minute))
	defer cancel()
	status, login := s.completeGitHub(ctx, actor, da)
	s.mu.Lock()
	dl.state.Status, dl.state.Login = status, login
	dl.state.UserCode, dl.state.VerificationURI = "", ""
	s.mu.Unlock()
}

func (s *Service) completeGitHub(ctx context.Context, actor domain.Actor, da *oauth2.DeviceAuthResponse) (GitHubStatus, string) {
	src := domain.SourceRef{Source: domain.SourceConsole, Key: "github_device"}
	// x/oauth2 implements RFC 8628 polling: it waits Interval between
	// polls, keeps waiting on authorization_pending, adds 5 s to the interval
	// on every slow_down, and stops at da.Expiry.
	tok, err := s.gh.oauth.DeviceAccessToken(ctx, da)
	if err != nil {
		status := deviceErrorStatus(err)
		s.log.InfoContext(ctx, "github device flow ended", "user", actor.UserID, "status", status)
		return status, ""
	}
	// The token proves control of the account; it is used once here and
	// never stored or logged.
	client, err := github.NewClient(github.WithHTTPClient(s.gh.hc), github.WithAuthToken(tok.AccessToken), github.WithURLs(&s.gh.api, nil))
	if err != nil {
		s.log.WarnContext(ctx, "github client setup failed", "user", actor.UserID, "error", err)
		return GitHubFailed, ""
	}
	u, _, err := client.Users.Get(ctx, "")
	if err != nil || u.GetID() <= 0 {
		s.log.WarnContext(ctx, "github user lookup failed", "user", actor.UserID, "error", err)
		return GitHubFailed, ""
	}
	id := domain.ExternalIdentity{
		Provider:    domain.ProviderGitHub,
		Subject:     strconv.FormatInt(u.GetID(), 10),
		DisplayName: u.GetName(),
		LoginName:   u.GetLogin(),
	}
	err = s.cfg.Store.InTx(ctx, func(ctx context.Context) error {
		_, err := s.bind(ctx, actor, id, src, "github_device")
		return err
	})
	switch {
	case err == nil:
		s.log.InfoContext(ctx, "github identity linked", "user", actor.UserID)
		return GitHubLinked, u.GetLogin()
	case errors.Is(err, domain.ErrPermissionDenied):
		s.auditDenial(ctx, actor, err, src)
		return GitHubRefused, ""
	default:
		s.log.WarnContext(ctx, "github link failed", "user", actor.UserID, "error", err)
		return GitHubFailed, ""
	}
}

func deviceErrorStatus(err error) GitHubStatus {
	var re *oauth2.RetrieveError
	switch {
	case errors.As(err, &re) && re.ErrorCode == "access_denied":
		return GitHubDenied
	case errors.As(err, &re) && re.ErrorCode == "expired_token",
		errors.Is(err, context.DeadlineExceeded):
		return GitHubExpired
	}
	return GitHubFailed
}
