package tailscale

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"github.com/muniperez/munibot/internal/domain"
)

type fakeWhoIs struct {
	resp     *apitype.WhoIsResponse
	err      error
	gotAddr  string
	gotCalls int
}

func (f *fakeWhoIs) WhoIs(_ context.Context, addr string) (*apitype.WhoIsResponse, error) {
	f.gotCalls++
	f.gotAddr = addr
	return f.resp, f.err
}

func operatorResponse() *apitype.WhoIsResponse {
	return &apitype.WhoIsResponse{
		Node: &tailcfg.Node{User: 12345},
		UserProfile: &tailcfg.UserProfile{
			ID:          12345,
			LoginName:   "operator@example.test",
			DisplayName: "Operator",
		},
	}
}

func requestFrom(addr string) *http.Request {
	req, _ := http.NewRequest(http.MethodGet, "https://munibot.example.test/", nil)
	req.RemoteAddr = addr
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	return req
}

func TestAuthenticateReturnsStableUserSubject(t *testing.T) {
	who := &fakeWhoIs{resp: operatorResponse()}
	a, err := New(who, nil)
	if err != nil {
		t.Fatal(err)
	}

	id, err := a.Authenticate(context.Background(), requestFrom("100.64.0.7:41641"))
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if who.gotAddr != "100.64.0.7:41641" {
		t.Fatalf("WhoIs addr = %q; forwarded headers must be ignored", who.gotAddr)
	}
	want := domain.ExternalIdentity{
		Provider:    domain.ProviderTailscale,
		Subject:     "12345",
		DisplayName: "Operator",
		LoginName:   "operator@example.test",
	}
	if id != want {
		t.Fatalf("identity = %+v, want %+v", id, want)
	}

	// A renamed login must keep the same subject: display fields are not identity.
	who.resp.UserProfile.LoginName = "renamed@example.test"
	renamed, err := a.Authenticate(context.Background(), requestFrom("100.64.0.7:41641"))
	if err != nil {
		t.Fatalf("Authenticate after rename: %v", err)
	}
	if renamed.Subject != id.Subject {
		t.Fatalf("subject changed on rename: %q -> %q", id.Subject, renamed.Subject)
	}
}

func TestAuthenticateRejectsUnverifiablePeers(t *testing.T) {
	tests := []struct {
		name string
		addr string
		resp func() *apitype.WhoIsResponse
		err  error
		code string
	}{
		{
			name: "tagged node",
			addr: "100.64.0.8:1",
			resp: func() *apitype.WhoIsResponse {
				r := operatorResponse()
				r.Node.Tags = []string{"tag:server"}
				return r
			},
			code: "tagged_node",
		},
		{
			name: "shared node",
			addr: "100.64.0.8:1",
			resp: func() *apitype.WhoIsResponse {
				r := operatorResponse()
				r.Node.Sharer = 999
				return r
			},
			code: "shared_node",
		},
		{
			name: "missing user profile",
			addr: "100.64.0.8:1",
			resp: func() *apitype.WhoIsResponse {
				r := operatorResponse()
				r.UserProfile = nil
				return r
			},
			code: "user_missing",
		},
		{
			name: "node and profile users differ",
			addr: "100.64.0.8:1",
			resp: func() *apitype.WhoIsResponse {
				r := operatorResponse()
				r.Node.User = 777
				return r
			},
			code: "user_mismatch",
		},
		{
			name: "unknown peer",
			addr: "198.51.100.4:1",
			err:  local.ErrPeerNotFound,
			code: "peer_unknown",
		},
		{
			name: "empty remote address",
			addr: "   ",
			code: "remote_addr_missing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			who := &fakeWhoIs{err: tt.err}
			if tt.resp != nil {
				who.resp = tt.resp()
			}
			a, err := New(who, nil)
			if err != nil {
				t.Fatal(err)
			}

			id, err := a.Authenticate(context.Background(), requestFrom(tt.addr))
			if !errors.Is(err, domain.ErrUnauthenticated) {
				t.Fatalf("err = %v, want unauthenticated", err)
			}
			var de *domain.Error
			if !errors.As(err, &de) || de.Code != tt.code {
				t.Fatalf("code = %v, want %q", err, tt.code)
			}
			if id != (domain.ExternalIdentity{}) {
				t.Fatalf("rejected request returned identity %+v", id)
			}
		})
	}
}

func TestAuthenticateFailsClosedWhenWhoIsUnavailable(t *testing.T) {
	who := &fakeWhoIs{err: errors.New("local API connection refused")}
	a, err := New(who, nil)
	if err != nil {
		t.Fatal(err)
	}

	id, err := a.Authenticate(context.Background(), requestFrom("100.64.0.7:41641"))
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
	if errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("provider outage must not be reported as an authentication result")
	}
	if id != (domain.ExternalIdentity{}) {
		t.Fatalf("outage returned identity %+v", id)
	}
}

func TestNewRejectsNilClient(t *testing.T) {
	if _, err := New(nil, nil); err == nil {
		t.Fatal("New(nil) succeeded")
	}
}
