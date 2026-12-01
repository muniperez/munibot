package console

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/seed/bootstrap"
)

const (
	enrollmentTestSubject = "42"
	enrollmentTestCode    = "TEST-CODE"
)

type enrollmentFixture struct {
	cfg    EnrollmentConfig
	clock  *portstest.Clock
	store  *portstest.Store
	server http.Handler
}

func newEnrollmentFixture(t *testing.T) *enrollmentFixture {
	t.Helper()
	clock := portstest.NewClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	store := portstest.NewStore(clock)
	f := &enrollmentFixture{clock: clock, store: store, cfg: EnrollmentConfig{
		Dir: t.TempDir(), Clock: clock, InTx: store.InTx,
		Users: store.Users(), Principals: store.Principals(), Workspaces: store.Workspaces(),
		Memberships: store.Memberships(), Audit: store.Audit(),
	}}
	f.start(t)
	f.issue(t, enrollmentTestCode, enrollmentTestSubject, clock.Now().Add(5*time.Minute))
	return f
}

func (f *enrollmentFixture) start(t *testing.T) {
	t.Helper()
	module, err := NewEnrollment(f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	auth := &portstest.Authenticator[*http.Request]{Func: func(req *http.Request) (domain.ExternalIdentity, error) {
		if req.RemoteAddr == "" {
			return domain.ExternalIdentity{}, domain.ErrUnauthenticated
		}
		return domain.ExternalIdentity{
			Provider: domain.ProviderTailscale, Subject: req.RemoteAddr,
			DisplayName: "Operator", LoginName: "operator@example.test",
		}, nil
	}}
	srv, err := New(Config{
		Authenticator: auth, Principals: &portstest.PrincipalResolver{Store: f.store},
		Authorizer: &portstest.Authorizer{}, Workspaces: StaticWorkspace(InitialWorkspaceID()), Modules: []Module{module},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.server = srv.Handler()
}

func (f *enrollmentFixture) issue(t *testing.T, code, subject string, expires time.Time) {
	t.Helper()
	body, err := json.Marshal(bootstrap.EnrollmentRecord{
		Version: 1, CodeSHA256: bootstrap.HashEnrollmentCode(code), TailscaleUserID: subject,
		IssuedAt: f.clock.Now(), ExpiresAt: expires, RunID: "test-run",
	})
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(f.cfg.Dir, pendingEnrollment+".seed")
	if err := os.WriteFile(next, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, filepath.Join(f.cfg.Dir, pendingEnrollment)); err != nil {
		t.Fatal(err)
	}
}

func (f *enrollmentFixture) request(method, path, subject, code, token, origin string) *httptest.ResponseRecorder {
	form := url.Values{"code": {code}, "csrf_token": {token}}
	req := httptest.NewRequest(method, "https://munibot.example.test"+path, strings.NewReader(form.Encode()))
	req.RemoteAddr = subject
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	f.server.ServeHTTP(w, req)
	return w
}

func (f *enrollmentFixture) token(t *testing.T, subject string) string {
	t.Helper()
	w := f.request("GET", "/enroll", subject, "", "", "")
	match := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if w.Code != http.StatusOK || len(match) != 2 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("enrollment form: status %d, no-store %q, has CSRF token %t", w.Code, w.Header().Get("Cache-Control"), len(match) == 2)
	}
	return match[1]
}

func (f *enrollmentFixture) post(subject, code, token string) *httptest.ResponseRecorder {
	return f.request("POST", "/enroll", subject, code, token, "https://munibot.example.test")
}

func (f *enrollmentFixture) assertUnenrolled(t *testing.T) {
	t.Helper()
	if _, err := f.store.GetWorkspace(t.Context(), InitialWorkspaceID()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("workspace lookup: %v, want not found", err)
	}
	if _, err := os.Stat(filepath.Join(f.cfg.Dir, consumedEnrollment)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("marker lookup: %v, want not found", err)
	}
}

func (f *enrollmentFixture) assertEnrolled(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	ws, err := f.store.GetWorkspace(ctx, InitialWorkspaceID())
	if err != nil {
		t.Fatal(err)
	}
	u, err := f.store.GetUser(ctx, ws.CreatedByUserID)
	if err != nil || !u.Active() {
		t.Fatalf("owner user = %+v, %v", u, err)
	}
	p, err := f.store.PrincipalByExternal(ctx, domain.ProviderTailscale, enrollmentTestSubject)
	if err != nil || p.UserID != u.ID || p.DisplayName != "Operator" {
		t.Fatalf("owner principal = %+v, %v", p, err)
	}
	members, err := f.store.ListMemberships(ctx, ws.ID)
	if err != nil || len(members) != 1 || members[0].Role != domain.RoleOwner ||
		members[0].UserID != u.ID || members[0].CreatedByUserID != u.ID {
		t.Fatalf("memberships = %+v, %v", members, err)
	}
	audit, err := f.store.ListAudit(ctx, ws.ID, ports.AuditFilter{})
	if err != nil || len(audit) != 1 || audit[0].Decision != domain.DecisionAllow || audit[0].ActorUserID != u.ID {
		t.Fatalf("workspace audit = %+v, %v", audit, err)
	}
	body, err := os.ReadFile(filepath.Join(f.cfg.Dir, consumedEnrollment))
	if err != nil {
		t.Fatal(err)
	}
	var rec bootstrap.EnrollmentRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.ConsumedAt == nil || !rec.ConsumedAt.Equal(ws.CreatedAt) || rec.RunID != "test-run" ||
		rec.TailscaleUserID != enrollmentTestSubject || rec.CodeSHA256 != bootstrap.HashEnrollmentCode(enrollmentTestCode) {
		t.Fatal("consumed marker does not preserve the seed record and committed owner")
	}
	for _, file := range []string{pendingEnrollment, claimedEnrollment} {
		if _, err := os.Stat(filepath.Join(f.cfg.Dir, file)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still exists: %v", file, err)
		}
	}
}

func TestEnrollmentRejectsInvalidProof(t *testing.T) {
	for _, tt := range []struct {
		name, subject, code string
		expired             bool
	}{
		{name: "wrong code", subject: enrollmentTestSubject, code: "WRONG"},
		{name: "expired at boundary", subject: enrollmentTestSubject, code: enrollmentTestCode, expired: true},
		{name: "wrong WhoIs identity", subject: "43", code: enrollmentTestCode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newEnrollmentFixture(t)
			if tt.expired {
				f.clock.Advance(5 * time.Minute)
			}
			if w := f.post(tt.subject, tt.code, f.token(t, tt.subject)); w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want forbidden", w.Code)
			}
			f.assertUnenrolled(t)
			events := f.store.AuditEvents()
			if len(events) != 1 || events[0].Decision != domain.DecisionDeny || events[0].ReasonCode != "invalid_proof" {
				t.Fatalf("denial audit = %+v", events)
			}
		})
	}
}

func TestEnrollmentRejectsRecordWithoutTailscaleUserID(t *testing.T) {
	f := newEnrollmentFixture(t)
	f.issue(t, enrollmentTestCode, "", f.clock.Now().Add(time.Minute))
	token := f.token(t, enrollmentTestSubject)
	if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unbound record: status = %d, want service unavailable", w.Code)
	}
	f.assertUnenrolled(t)
}

func TestEnrollmentRequiresWhoIsAndSameOriginCSRF(t *testing.T) {
	f := newEnrollmentFixture(t)
	if w := f.request("GET", "/enroll", "", "", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous enrollment GET = %d", w.Code)
	}
	if w := f.request("GET", "/", enrollmentTestSubject, "", "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("ordinary route before enrollment = %d", w.Code)
	}
	token := f.token(t, enrollmentTestSubject)
	for _, tt := range []struct{ name, subject, token, origin string }{
		{"missing CSRF", enrollmentTestSubject, "", ""},
		{"different peer's CSRF", "43", token, ""},
		{"cross origin", enrollmentTestSubject, token, "https://other.example.test"},
		{"insecure origin", enrollmentTestSubject, token, "http://munibot.example.test"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if w := f.request("POST", "/enroll", tt.subject, enrollmentTestCode, tt.token, tt.origin); w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want forbidden", w.Code)
			}
		})
	}
	f.assertUnenrolled(t)
}

func TestEnrollmentReplacementAndSingleUse(t *testing.T) {
	f := newEnrollmentFixture(t)
	token := f.token(t, enrollmentTestSubject)
	f.issue(t, "OLD-CODE", enrollmentTestSubject, f.clock.Now().Add(5*time.Minute))
	f.issue(t, enrollmentTestCode, enrollmentTestSubject, f.clock.Now().Add(5*time.Minute))
	if w := f.post(enrollmentTestSubject, "OLD-CODE", token); w.Code != http.StatusForbidden {
		t.Fatalf("old code status = %d", w.Code)
	}
	if w := f.post(enrollmentTestSubject, " test-\ncode ", token); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("redemption: %d → %q", w.Code, w.Header().Get("Location"))
	}
	f.assertEnrolled(t)
	if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusConflict {
		t.Fatalf("reuse status = %d", w.Code)
	}
	if err := os.Remove(filepath.Join(f.cfg.Dir, consumedEnrollment)); err != nil {
		t.Fatal(err)
	}
	f.issue(t, "OTHER-CODE", "43", f.clock.Now().Add(time.Minute))
	if w := f.request("GET", "/enroll", "43", "", "", ""); w.Code != http.StatusConflict {
		t.Fatalf("existing workspace without marker: got %d", w.Code)
	}
}

func TestEnrollmentRateLimit(t *testing.T) {
	f := newEnrollmentFixture(t)
	token := f.token(t, enrollmentTestSubject)
	otherToken := f.token(t, "43")
	for i := 0; i < enrollmentAttempts; i++ {
		if w := f.post("43", enrollmentTestCode, otherToken); w.Code != http.StatusForbidden {
			t.Fatalf("unbound tailnet user: %d", w.Code)
		}
		if w := f.post(enrollmentTestSubject, "WRONG", token); w.Code != http.StatusForbidden {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("limited attempt: status %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	f.assertUnenrolled(t)
	f.clock.Advance(enrollmentWindow)
	if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusSeeOther {
		t.Fatalf("after limit resets: %d", w.Code)
	}
}

func TestEnrollmentConcurrentRedemption(t *testing.T) {
	f := newEnrollmentFixture(t)
	token := f.token(t, enrollmentTestSubject)
	const requests = 10
	start := make(chan struct{})
	results := make(chan int, requests)
	for range requests {
		go func() {
			<-start
			results <- f.post(enrollmentTestSubject, enrollmentTestCode, token).Code
		}()
	}
	close(start)
	winners := 0
	for range requests {
		switch status := <-results; status {
		case http.StatusSeeOther:
			winners++
		case http.StatusConflict:
		default:
			t.Errorf("unexpected status %d", status)
		}
	}
	if winners != 1 {
		t.Fatalf("%d enrollments succeeded, want 1", winners)
	}
	f.assertEnrolled(t)
}

func TestEnrollmentReissueDuringRedemption(t *testing.T) {
	f := newEnrollmentFixture(t)
	f.cfg.InTx = func(ctx context.Context, fn func(context.Context) error) error {
		f.issue(t, "NEW-CODE", enrollmentTestSubject, f.clock.Now().Add(time.Minute))
		return f.store.InTx(ctx, fn)
	}
	f.start(t)
	token := f.token(t, enrollmentTestSubject)
	if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusForbidden {
		t.Fatalf("superseded attempt status = %d", w.Code)
	}
	f.assertUnenrolled(t)
	f.cfg.InTx = f.store.InTx
	f.start(t)
	token = f.token(t, enrollmentTestSubject)
	if w := f.post(enrollmentTestSubject, "NEW-CODE", token); w.Code != http.StatusSeeOther {
		t.Fatalf("replacement attempt status = %d", w.Code)
	}
}

func TestEnrollmentReconcilesClaimAfterTransactionFailure(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "rollback"
		if committed {
			name = "commit with lost acknowledgement"
		}
		t.Run(name, func(t *testing.T) {
			f := newEnrollmentFixture(t)
			f.cfg.InTx = func(ctx context.Context, fn func(context.Context) error) error {
				if err := f.store.InTx(ctx, func(ctx context.Context) error {
					if err := fn(ctx); err != nil {
						return err
					}
					if !committed {
						return errors.New("synthetic rollback")
					}
					return nil
				}); err != nil {
					return err
				}
				return errors.New("synthetic lost acknowledgement")
			}
			f.start(t)
			token := f.token(t, enrollmentTestSubject)
			if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("transaction error status = %d", w.Code)
			}
			if !committed {
				f.assertUnenrolled(t)
				if _, err := f.store.PrincipalByExternal(t.Context(), domain.ProviderTailscale, enrollmentTestSubject); !errors.Is(err, domain.ErrNotFound) {
					t.Fatalf("principal was not rolled back: %v", err)
				}
			}
			f.cfg.InTx = f.store.InTx
			f.start(t)
			if committed {
				if w := f.request("GET", "/enroll", enrollmentTestSubject, "", "", ""); w.Code != http.StatusConflict {
					t.Fatalf("after successful commit: %d", w.Code)
				}
			} else {
				// Seed can replace the pending code before the daemon recovers.
				f.issue(t, "REISSUED", enrollmentTestSubject, f.clock.Now().Add(time.Minute))
				token = f.token(t, enrollmentTestSubject)
				if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusForbidden {
					t.Fatalf("rollback restored a superseded code: %d", w.Code)
				}
				f.issue(t, enrollmentTestCode, enrollmentTestSubject, f.clock.Now().Add(time.Minute))
				if w := f.post(enrollmentTestSubject, enrollmentTestCode, token); w.Code != http.StatusSeeOther {
					t.Fatalf("retry after rollback: %d", w.Code)
				}
			}
			f.assertEnrolled(t)
		})
	}
}
