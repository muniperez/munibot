package console

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"time"

	"github.com/muniperez/munibot/internal/auth/link"
	"github.com/muniperez/munibot/internal/domain"
)

// LinkModule is the identity-linking page: it lists the user's principals,
// issues Discord link codes, starts the GitHub device flow, and unlinks.
// Every route acts only for the session user; linking needs only workspace
// read access because it grants nothing by itself.
type LinkModule struct {
	Links  *link.Service
	Logger *slog.Logger

	router *Router
	status *template.Template
}

type linkIdentity struct {
	ID         string
	Provider   domain.Provider
	Label      string
	Unlinkable bool
}

type linkPageData struct {
	Identities     []linkIdentity
	DiscordCode    string
	DiscordExpires time.Time
	GitHubEnabled  bool
	Error          string
}

type linkStatusData struct {
	link.GitHubState
	CSRFToken string
}

// RegisterRoutes implements [Module]. It panics if its templates fail to
// parse, which is a build defect.
func (m *LinkModule) RegisterRoutes(r *Router) {
	if m.Logger == nil {
		m.Logger = slog.Default()
	}
	m.router = r
	if err := r.AddTemplates(templateFS, "templates/link.html"); err != nil {
		panic(err)
	}
	m.status = template.Must(template.ParseFS(templateFS, "templates/link_github_status.html"))
	r.AddNav(NavItem{Label: "Identities", Path: "/link"})
	r.HandleFunc("GET /link", domain.ActionRead, func(w http.ResponseWriter, req *http.Request) {
		m.page(w, req, http.StatusOK, linkPageData{})
	})
	r.HandleFunc("POST /link/discord", domain.ActionRead, m.issueDiscord)
	r.HandleFunc("POST /link/github", domain.ActionRead, m.startGitHub)
	r.HandleFunc("GET /link/github/status", domain.ActionRead, m.githubStatus)
	r.HandleFunc("POST /link/unlink/{id}", domain.ActionRead, m.unlink)
}

func sessionActor(req *http.Request) (domain.Actor, Session) {
	s, _ := SessionFrom(req.Context())
	return domain.Actor{UserID: s.User.ID, WorkspaceID: s.WorkspaceID}, s
}

func (m *LinkModule) page(w http.ResponseWriter, req *http.Request, status int, data linkPageData) {
	actor, _ := sessionActor(req)
	ps, err := m.Links.Principals(req.Context(), actor.UserID)
	if err != nil {
		// Terminal: fail renders this page, so it must not be called here.
		m.Logger.WarnContext(req.Context(), "list principals failed", "error", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	for _, p := range ps {
		if !p.Active() {
			continue
		}
		label := p.LoginName
		if label == "" {
			label = p.DisplayName
		}
		data.Identities = append(data.Identities, linkIdentity{
			ID: p.ID.String(), Provider: p.Provider, Label: label,
			Unlinkable: m.Links.UnlinkEnabled() && link.Linkable(p.Provider),
		})
	}
	data.GitHubEnabled = m.Links.GitHubEnabled()
	m.router.Render(w, req, status, "link", data)
}

// fail renders a safe message for permanent domain errors and a generic
// one otherwise.
func (m *LinkModule) fail(w http.ResponseWriter, req *http.Request, err error) {
	status, msg := http.StatusInternalServerError, "Something went wrong."
	var de *domain.Error
	switch domain.KindOf(err) {
	case domain.KindInvalid, domain.KindFailedPrecondition:
		status = http.StatusBadRequest
	case domain.KindNotFound:
		status = http.StatusNotFound
	case domain.KindPermissionDenied:
		status = http.StatusForbidden
	case domain.KindQuotaExhausted:
		status = http.StatusTooManyRequests
	case domain.KindUnavailable:
		status, msg = http.StatusServiceUnavailable, "A dependency is unavailable; try again shortly."
	}
	if status < 500 && errors.As(err, &de) && de.Message != "" {
		msg = de.Message
	}
	if status >= 500 {
		m.Logger.WarnContext(req.Context(), "link request failed", "error", err)
	}
	if req.Method == http.MethodGet {
		http.Error(w, msg, status)
		return
	}
	m.page(w, req, status, linkPageData{Error: msg})
}

func (m *LinkModule) issueDiscord(w http.ResponseWriter, req *http.Request) {
	actor, _ := sessionActor(req)
	c, err := m.Links.IssueDiscordCode(req.Context(), actor)
	if err != nil {
		m.fail(w, req, err)
		return
	}
	m.page(w, req, http.StatusOK, linkPageData{DiscordCode: c.Code, DiscordExpires: c.ExpiresAt})
}

func (m *LinkModule) startGitHub(w http.ResponseWriter, req *http.Request) {
	actor, _ := sessionActor(req)
	if _, err := m.Links.StartGitHub(req.Context(), actor); err != nil {
		m.fail(w, req, err)
		return
	}
	http.Redirect(w, req, "/link", http.StatusSeeOther)
}

func (m *LinkModule) githubStatus(w http.ResponseWriter, req *http.Request) {
	if !m.Links.GitHubEnabled() {
		http.NotFound(w, req)
		return
	}
	actor, s := sessionActor(req)
	data := linkStatusData{GitHubState: m.Links.GitHubStatus(actor.UserID), CSRFToken: s.CSRFToken}
	var buf bytes.Buffer
	if err := m.status.ExecuteTemplate(&buf, "link_github_status", data); err != nil {
		m.fail(w, req, fmt.Errorf("render github link status: %w", err))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

func (m *LinkModule) unlink(w http.ResponseWriter, req *http.Request) {
	actor, _ := sessionActor(req)
	id, err := domain.ParseID[domain.PrincipalID](req.PathValue("id"))
	if err == nil {
		err = m.Links.Unlink(req.Context(), actor, id)
	}
	if err != nil {
		m.fail(w, req, err)
		return
	}
	http.Redirect(w, req, "/link", http.StatusSeeOther)
}
