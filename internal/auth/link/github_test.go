package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

// fakeGitHub serves the device flow and /user. Token responses are consumed
// in order; the last one repeats.
type fakeGitHub struct {
	t         *testing.T
	mu        sync.Mutex
	responses []map[string]any
	polls     int
	pollTimes []time.Time
	expiresIn int
}

const fakeToken = "gho_synthetic_test_token"

func (g *fakeGitHub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/device/code", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "Iv1.synthetic" || r.FormValue("client_secret") != "" {
			g.t.Errorf("device code form = %v", r.Form)
		}
		g.mu.Lock()
		exp := g.expiresIn
		g.mu.Unlock()
		if exp == 0 {
			exp = 900
		}
		writeJSON(w, map[string]any{"device_code": "dev-1", "user_code": "WDJB-MJHT",
			"verification_uri": "https://github.com/login/device", "expires_in": exp, "interval": 1})
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("device_code") != "dev-1" || r.FormValue("client_id") != "Iv1.synthetic" || r.FormValue("client_secret") != "" {
			g.t.Errorf("token form = %v", r.Form)
		}
		g.mu.Lock()
		resp := g.responses[min(g.polls, len(g.responses)-1)]
		g.polls++
		g.pollTimes = append(g.pollTimes, time.Now())
		g.mu.Unlock()
		writeJSON(w, resp) // GitHub reports device flow errors with 200
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fakeToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"id": 4242, "login": "octo-cat", "name": "Octo"})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

var (
	pending  = map[string]any{"error": "authorization_pending"}
	slowDown = map[string]any{"error": "slow_down", "interval": 10}
	granted  = map[string]any{"access_token": fakeToken, "token_type": "bearer", "scope": ""}
)

func newGitHubFixture(t *testing.T, responses ...map[string]any) (*fixture, *fakeGitHub) {
	t.Helper()
	return newGitHubFixtureExp(t, 0, responses...)
}

func newGitHubFixtureExp(t *testing.T, expiresIn int, responses ...map[string]any) (*fixture, *fakeGitHub) {
	t.Helper()
	gh := &fakeGitHub{t: t, responses: responses, expiresIn: expiresIn}
	srv := httptest.NewServer(gh.handler())
	t.Cleanup(srv.Close)
	f := newFixture(t, func(c *Config) {
		c.GitHub = GitHubConfig{ClientID: "Iv1.synthetic", WebBaseURL: srv.URL, APIBaseURL: srv.URL, HTTPClient: srv.Client()}
	})
	return f, gh
}

func (f *fixture) runGitHub(t *testing.T, a domain.Actor) GitHubState {
	t.Helper()
	st, err := f.svc.StartGitHub(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != GitHubPending || st.UserCode != "WDJB-MJHT" || st.VerificationURI == "" {
		t.Fatalf("start state = %+v", st)
	}
	if again, err := f.svc.StartGitHub(context.Background(), a); err != nil || again != st {
		t.Fatalf("restart while pending = %+v, %v", again, err)
	}
	f.svc.mu.Lock()
	done := f.svc.pending[a.UserID].done
	f.svc.mu.Unlock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("device flow did not finish")
	}
	return f.svc.GitHubStatus(a.UserID)
}

func TestGitHubDeviceFlow(t *testing.T) {
	cases := []struct {
		name      string
		responses []map[string]any
		want      GitHubStatus
		minPolls  int
		// minGap is the minimum wait before the second poll.
		minGap time.Duration
	}{
		{"pending then success", []map[string]any{pending, granted}, GitHubLinked, 2, time.Second},
		{"slow_down then success", []map[string]any{slowDown, granted}, GitHubLinked, 2, 6 * time.Second},
		{"denied", []map[string]any{pending, {"error": "access_denied"}}, GitHubDenied, 2, 0},
		{"expired", []map[string]any{{"error": "expired_token"}}, GitHubExpired, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, gh := newGitHubFixture(t, tc.responses...)
			st := f.runGitHub(t, f.a)
			if st.Status != tc.want || st.UserCode != "" {
				t.Fatalf("state = %+v, want %s", st, tc.want)
			}
			gh.mu.Lock()
			polls, times := gh.polls, gh.pollTimes
			gh.mu.Unlock()
			if polls < tc.minPolls {
				t.Fatalf("polls = %d", polls)
			}
			// slow_down must add 5 s to the 1 s interval (RFC 8628 3.5).
			if tc.minGap > 0 && times[1].Sub(times[0]) < tc.minGap-100*time.Millisecond {
				t.Fatalf("second poll after %v, want >= %v", times[1].Sub(times[0]), tc.minGap)
			}
			owner := f.owner(t, domain.ProviderGitHub, "4242")
			if tc.want == GitHubLinked {
				if owner != f.a.UserID || st.Login != "octo-cat" {
					t.Fatalf("owner = %v, login %q", owner, st.Login)
				}
				if ev := f.audits(t, domain.DecisionAllow); len(ev) != 1 || ev[0].ReasonCode != "github_device" {
					t.Fatalf("audits = %+v", ev)
				}
			} else if owner != (domain.UserID{}) {
				t.Fatal("linked without authorization")
			}
		})
	}
}

func TestGitHubRebindingRefused(t *testing.T) {
	t.Parallel()
	f, _ := newGitHubFixture(t, granted)
	if st := f.runGitHub(t, f.b); st.Status != GitHubLinked {
		t.Fatalf("b: %+v", st)
	}
	if st := f.runGitHub(t, f.a); st.Status != GitHubRefused {
		t.Fatalf("a: %+v", st)
	}
	if got := f.owner(t, domain.ProviderGitHub, "4242"); got != f.b.UserID {
		t.Fatalf("4242 moved to %v", got)
	}
	if ev := f.audits(t, domain.DecisionDeny); len(ev) != 1 || ev[0].ActorUserID != f.a.UserID {
		t.Fatalf("deny audits = %+v", ev)
	}
}

func TestGitHubDisabledWithoutClientID(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.StartGitHub(context.Background(), f.a); !errors.Is(err, ErrGitHubOff) {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubHardDeadline(t *testing.T) {
	t.Parallel()
	f, _ := newGitHubFixtureExp(t, 2, pending)
	start := time.Now()
	if st := f.runGitHub(t, f.a); st.Status != GitHubExpired {
		t.Fatalf("state = %+v", st)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("polled for %v past a 2 s expiry", d)
	}
}

func TestGitHubStartAfterCloseRefused(t *testing.T) {
	t.Parallel()
	f, _ := newGitHubFixture(t, pending)
	f.svc.Close()
	if _, err := f.svc.StartGitHub(context.Background(), f.a); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if st := f.svc.GitHubStatus(f.a.UserID); st.Status != GitHubNone {
		t.Fatalf("state = %+v", st)
	}
}
