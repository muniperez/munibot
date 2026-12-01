package console

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// maxBodyBytes bounds request bodies; console forms are small.
const maxBodyBytes = 1 << 20

// contentSecurityPolicy forbids inline script and style; pages must use
// embedded static assets only.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"font-src 'self'; connect-src 'self'; manifest-src 'self'; worker-src 'self'; " +
	"form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// Session is the authenticated, authorized caller of one console request.
// Handlers obtain it with [SessionFrom].
type Session struct {
	Identity    domain.ExternalIdentity
	User        domain.User
	WorkspaceID domain.WorkspaceID
	// CSRFToken must accompany unsafe requests (header X-CSRF-Token or form
	// field csrf_token). Templates receive it as .CSRFToken.
	CSRFToken string
}

type sessionKey struct{}

// SessionFrom returns the session placed by the guard on routes registered
// with [Router.Handle]. ok is false on public routes.
func SessionFrom(ctx context.Context) (Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(Session)
	return s, ok
}

// WorkspaceResolver picks the workspace a user's console requests act in.
// v1 is single workspace; multi-workspace support replaces the resolver
// without changing the middleware.
type WorkspaceResolver interface {
	ConsoleWorkspace(ctx context.Context, user domain.User) (domain.WorkspaceID, error)
}

// StaticWorkspace always resolves to one workspace.
type StaticWorkspace domain.WorkspaceID

// ConsoleWorkspace implements [WorkspaceResolver].
func (w StaticWorkspace) ConsoleWorkspace(context.Context, domain.User) (domain.WorkspaceID, error) {
	return domain.WorkspaceID(w), nil
}

// guard authenticates, resolves the principal and workspace, authorizes
// action, and enforces CSRF before calling next. It fails closed: any error
// ends the request with a generic status and no account disclosure.
func (s *Server) guard(pattern string, action domain.Action, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		w.Header().Set("Cache-Control", "no-store")

		id, err := s.cfg.Authenticator.Authenticate(ctx, r)
		if err == nil {
			err = id.Validate()
		}
		if err != nil {
			s.deny(w, r, pattern, "authenticate", err)
			return
		}
		rp, err := s.cfg.Principals.ResolvePrincipal(ctx, id)
		if err != nil {
			s.deny(w, r, pattern, "resolve_principal", err)
			return
		}
		ws, err := s.cfg.Workspaces.ConsoleWorkspace(ctx, rp.User)
		if err != nil {
			s.deny(w, r, pattern, "resolve_workspace", err)
			return
		}
		err = s.cfg.Authorizer.Authorize(ctx, ports.AuthzRequest{
			UserID:      rp.User.ID,
			WorkspaceID: ws,
			Action:      action,
			TargetType:  "console_route",
			TargetID:    pattern,
			Source:      domain.SourceRef{Source: domain.SourceConsole, Key: r.Method + " " + r.URL.Path},
		})
		if err != nil {
			s.deny(w, r, pattern, "authorize", err)
			return
		}

		sess := Session{Identity: id, User: rp.User, WorkspaceID: ws, CSRFToken: s.csrfToken(rp.User.ID)}
		if !safeMethod(r.Method) && !validCSRF(r, sess.CSRFToken) {
			s.deny(w, r, pattern, "csrf", domain.ErrPermissionDenied)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, sessionKey{}, sess)))
	})
}

type enrollmentHandler func(http.ResponseWriter, *http.Request, domain.ExternalIdentity, string)

// enrollmentGuard authenticates WhoIs without creating a regular console session.
func (s *Server) enrollmentGuard(next enrollmentHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, err := s.cfg.Authenticator.Authenticate(r.Context(), r)
		if err == nil && (id.Provider != domain.ProviderTailscale || id.Subject == "") {
			err = domain.ErrUnauthenticated
		}
		if err != nil {
			s.deny(w, r, "/enroll", "authenticate", err)
			return
		}
		token := s.csrfTokenFor("owner-enrollment:" + id.Subject)
		if !safeMethod(r.Method) {
			// The global cross-origin guard runs first. Also require any
			// supplied Origin to be HTTPS and exactly this console's origin.
			origin := r.Header.Get("Origin")
			if (origin != "" && origin != "https://"+r.Host) || !validCSRF(r, token) {
				s.deny(w, r, "/enroll", "csrf", domain.ErrPermissionDenied)
				return
			}
		}
		next(w, r, id, token)
	})
}

func (s *Server) deny(w http.ResponseWriter, r *http.Request, pattern, stage string, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, domain.ErrUnauthenticated):
		status = http.StatusUnauthorized
	case errors.Is(err, domain.ErrPermissionDenied):
		status = http.StatusForbidden
	case errors.Is(err, domain.ErrUnavailable):
		status = http.StatusServiceUnavailable
	}
	s.cfg.Logger.Warn("console request denied", slog.String("stage", stage),
		slog.String("route", pattern), slog.Int("status", status), slog.String("error_code", domain.CodeOf(err)))
	http.Error(w, http.StatusText(status), status)
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

func validCSRF(r *http.Request, want string) bool {
	got := r.Header.Get("X-CSRF-Token")
	if got == "" {
		got = r.PostFormValue("csrf_token")
	}
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// csrfToken derives a per-user token from a per-process random key.
func (s *Server) csrfToken(user domain.UserID) string {
	return s.csrfTokenFor(user.String())
}

func (s *Server) csrfTokenFor(subject string) string {
	m := hmac.New(sha256.New, s.csrfKey)
	fmt.Fprint(m, subject)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func newCSRFKey() ([]byte, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, fmt.Errorf("generate csrf key: %w", err)
	}
	return k, nil
}

// secure wraps every response (including public routes) with recovery, the
// security headers, a body limit, and browser cross-origin protection.
func (s *Server) secure(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler {
				s.cfg.Logger.Error("console handler panic", slog.Any("panic", v))
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			} else if v == http.ErrAbortHandler {
				panic(v)
			}
		}()
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		cop.Handler(next).ServeHTTP(w, r)
	})
}
