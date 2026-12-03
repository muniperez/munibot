// Package console is MuniBot's private HTTPS web console.
//
// # Extension points for pages
//
// A page package implements [Module] and is passed in [Config.Modules] (or
// to [Server.Register] before [Server.Serve]). In RegisterRoutes it:
//
//   - registers routes with [Router.Handle] / [Router.HandleFunc], always
//     naming the [domain.Action] the route requires. The guard
//     authenticates, resolves the principal and workspace, authorizes the
//     action and verifies CSRF on unsafe methods, then puts a [Session] in
//     the request context ([SessionFrom]);
//   - adds page templates with [Router.AddTemplates]. A page file defines
//     "title" and "content" blocks; it is rendered inside the shared layout
//     with [Router.Render]. Pages and fragments must not use inline script or
//     style (strict CSP);
//   - adds navigation with [Router.AddNav];
//   - adds static assets by serving them from its own embed.FS under
//     /static/<module>/ via [Router.Static].
//
// htmx requests carry the CSRF token automatically (layout hx-headers).
// Plain HTML forms must include <input type="hidden" name="csrf_token"
// value="{{.CSRFToken}}"> via the page data's token (see [Router.Render],
// the top-level .CSRFToken).
//
// The built-in enrollment module has a separate WhoIs-only guard because
// there is no principal to resolve until the first owner enrolls.
// Public routes are limited to /healthz, /readyz, /manifest.webmanifest,
// /sw.js and /static/.
package console

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Module contributes routes, templates and navigation to the console.
type Module interface {
	RegisterRoutes(r *Router)
}

// ReadinessCheck reports whether a dependency is ready. Errors are logged
// and never returned to the caller.
type ReadinessCheck func(ctx context.Context) error

// Config configures a [Server]. Authenticator, Principals, Authorizer and
// Workspaces are required: the server refuses to start without them.
type Config struct {
	Authenticator ports.HTTPAuthenticator
	Principals    ports.PrincipalResolver
	Authorizer    ports.Authorizer
	Workspaces    WorkspaceResolver

	Modules   []Module
	Readiness []ReadinessCheck
	Logger    *slog.Logger
}

// Server is the console HTTP server.
type Server struct {
	cfg     Config
	mux     *http.ServeMux
	tmpl    *templates
	csrfKey []byte
	router  *Router
}

// New builds a server and registers cfg.Modules.
func New(cfg Config) (*Server, error) {
	if cfg.Authenticator == nil || cfg.Principals == nil || cfg.Authorizer == nil || cfg.Workspaces == nil {
		return nil, errors.New("console: authenticator, principal resolver, authorizer and workspace resolver are required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	tmpl, err := newTemplates()
	if err != nil {
		return nil, err
	}
	key, err := newCSRFKey()
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux(), tmpl: tmpl, csrfKey: key}
	s.router = &Router{s: s}
	if err := s.registerBuiltins(); err != nil {
		return nil, err
	}
	for _, m := range cfg.Modules {
		s.Register(m)
	}
	return s, nil
}

// Register lets m add routes. Call before serving; registering a duplicate
// pattern panics (net/http behavior).
func (s *Server) Register(m Module) { m.RegisterRoutes(s.router) }

// Handler returns the full handler, including security middleware.
func (s *Server) Handler() http.Handler { return s.secure(s.mux) }

// Streaming routes (websocket, terminal) must clear the write and read
// deadlines for their connection with [http.ResponseController]
// (SetWriteDeadline / SetReadDeadline with a zero time).
//
// Serve serves on l until ctx is canceled, then shuts down gracefully.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(s.cfg.Logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()
	select {
	case err := <-errc:
		return fmt.Errorf("console serve: %w", err)
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("console shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("console serve: %w", err)
	}
	return nil
}

// Router is the registration surface handed to modules.
type Router struct{ s *Server }

// Handle registers an authenticated route. pattern uses net/http ServeMux
// syntax (e.g. "GET /jobs/{id}"). action is the authorization the caller
// needs in their workspace.
func (r *Router) Handle(pattern string, action domain.Action, h http.Handler) {
	if !action.Valid() {
		panic(fmt.Sprintf("console: route %q uses undefined action %q", pattern, action))
	}
	r.s.mux.Handle(pattern, r.s.guard(pattern, action, h))
}

// HandleFunc is [Router.Handle] for a handler function.
func (r *Router) HandleFunc(pattern string, action domain.Action, h http.HandlerFunc) {
	r.Handle(pattern, action, h)
}

// handleEnrollment is intentionally limited to the two owner bootstrap routes.
func (r *Router) handleEnrollment(form, submit enrollmentHandler) {
	r.s.mux.Handle("GET /enroll", r.s.enrollmentGuard(form))
	r.s.mux.Handle("POST /enroll", r.s.enrollmentGuard(submit))
}

// AddTemplates parses page templates from fsys matching patterns. Each page
// is named by its file name without extension.
func (r *Router) AddTemplates(fsys fs.FS, patterns ...string) error {
	return r.s.tmpl.add(fsys, patterns...)
}

// AddNav appends a primary navigation entry.
func (r *Router) AddNav(n NavItem) { r.s.tmpl.addNav(n) }

// Render writes the named page inside the layout. data is available to the
// page as .Data. On error it responds 500 and logs.
func (r *Router) Render(w http.ResponseWriter, req *http.Request, status int, page string, data any) {
	if err := r.s.tmpl.render(w, req, status, page, data); err != nil {
		r.s.cfg.Logger.Error("console render failed", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

// Static serves assets from fsys under /static/<name>/. They are public and
// must contain no secrets or per-user data.
func (r *Router) Static(name string, fsys fs.FS) {
	prefix := "/static/" + name + "/"
	r.s.mux.Handle("GET "+prefix, http.StripPrefix(prefix, http.FileServerFS(fsys)))
}

func (s *Server) registerBuiltins() error {
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return fmt.Errorf("static assets: %w", err)
	}
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	s.mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		http.ServeFileFS(w, r, static, "manifest.webmanifest")
	})
	s.mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, static, "sw.js")
	})
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok\n"))
	})
	s.mux.HandleFunc("GET /readyz", s.ready)
	s.router.HandleFunc("GET /{$}", domain.ActionRead, func(w http.ResponseWriter, r *http.Request) {
		s.router.Render(w, r, http.StatusOK, "layout_home", nil)
	})
	return nil
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	for _, c := range s.cfg.Readiness {
		if err := c(ctx); err != nil {
			s.cfg.Logger.Warn("console readiness check failed", slog.Any("error", err))
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
	}
	_, _ = w.Write([]byte("ready\n"))
}
