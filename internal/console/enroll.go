package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/seed/bootstrap"
)

const (
	enrollmentAttempts = 5
	enrollmentWindow   = time.Minute
)

var errEnrollmentSuperseded = errors.New("owner enrollment code was superseded")

// InitialWorkspaceID is the reserved v1 workspace for owner enrollment.
// The daemon should use it in its workspace resolver from first boot.
func InitialWorkspaceID() domain.WorkspaceID {
	return domain.IDFromUUID[domain.WorkspaceID](uuid.MustParse("c7c1d479-0b53-4a14-88e7-3ff78ce2023f"))
}

// EnrollmentConfig supplies the identity repositories sharing a transaction
// runner (for example postgres.DB.WithTx). Register the module on the private
// console configured with the WhoIs HTTP authenticator.
type EnrollmentConfig struct {
	InTx        func(context.Context, func(context.Context) error) error
	Users       ports.UserRepository
	Principals  ports.PrincipalRepository
	Workspaces  ports.WorkspaceRepository
	Memberships ports.MembershipRepository
	Audit       ports.AuditRepository
	// Dir defaults to the seed bootstrap's enrollment directory.
	Dir   string
	Clock ports.Clock
}

// Enrollment serves the single-owner bootstrap flow. One daemon owns the
// enrollment directory; its requests serialize across the database and files.
type Enrollment struct {
	cfg    EnrollmentConfig
	files  enrollmentFiles
	mu     sync.Mutex
	window time.Time
	tries  int
}

// NewEnrollment builds the owner enrollment console module.
func NewEnrollment(cfg EnrollmentConfig) (*Enrollment, error) {
	if cfg.InTx == nil || cfg.Users == nil || cfg.Principals == nil || cfg.Workspaces == nil ||
		cfg.Memberships == nil || cfg.Audit == nil {
		return nil, errors.New("console enrollment: transaction runner and identity repositories are required")
	}
	if cfg.Dir == "" {
		cfg.Dir = bootstrap.EnrollmentDir
	}
	if cfg.Clock == nil {
		cfg.Clock = ports.SystemClock{}
	}
	return &Enrollment{cfg: cfg, files: enrollmentFiles{cfg.Dir}}, nil
}

// RegisterRoutes implements [Module].
func (e *Enrollment) RegisterRoutes(r *Router) {
	if err := r.AddTemplates(templateFS, "templates/enroll.html"); err != nil {
		panic(fmt.Errorf("console enrollment: %w", err))
	}
	handle := func(submit bool) enrollmentHandler {
		return func(w http.ResponseWriter, req *http.Request, id domain.ExternalIdentity, token string) {
			status, retry, err := e.handle(req, id, submit)
			if err != nil {
				r.s.cfg.Logger.ErrorContext(req.Context(), "owner enrollment failed", "error", err)
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}
			if status == http.StatusSeeOther {
				http.Redirect(w, req, "/", status)
				return
			}
			if retry > 0 {
				w.Header().Set("Retry-After", strconv.FormatInt(int64((retry+time.Second-1)/time.Second), 10))
			}
			if status != http.StatusOK && status != http.StatusForbidden && status != http.StatusTooManyRequests {
				http.Error(w, http.StatusText(status), status)
				return
			}
			r.Render(w, req, status, "enroll", struct {
				CSRFToken string
				Rejected  bool
				Limited   bool
			}{token, status == http.StatusForbidden, status == http.StatusTooManyRequests})
		}
	}
	r.handleEnrollment(handle(false), handle(true))
}

func (e *Enrollment) handle(req *http.Request, id domain.ExternalIdentity, submit bool) (int, time.Duration, error) {
	ctx := req.Context()
	e.mu.Lock()
	defer e.mu.Unlock()

	initialized, err := e.initialized(ctx)
	if err != nil {
		return 0, 0, err
	}
	if initialized {
		return http.StatusConflict, 0, nil
	}
	if !submit {
		return http.StatusOK, 0, nil
	}

	now := e.cfg.Clock.Now().UTC()
	pending, err := e.files.pending()
	if errors.Is(err, errNoEnrollment) {
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	// Other tailnet users cannot exhaust the approved user's attempt budget.
	if !pending.allows(id) {
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	}
	if !now.Before(e.window) {
		e.window, e.tries = now.Add(enrollmentWindow), 0
	}
	if e.tries >= enrollmentAttempts {
		e.deny(ctx, "rate_limited", now)
		return http.StatusTooManyRequests, e.window.Sub(now), nil
	}
	e.tries++
	code := req.PostFormValue("code")
	if !pending.valid(id, code, now) {
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	}
	// Claim by rename and validate what was actually moved. Seed can
	// atomically replace owner.json between the first read and the claim.
	claimed, err := e.files.claim()
	if errors.Is(err, errNoEnrollment) {
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	now = e.cfg.Clock.Now().UTC()
	if !claimed.valid(id, code, now) {
		if err := e.files.restore(); err != nil {
			return 0, 0, err
		}
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	}

	if err := e.createOwner(ctx, id, claimed.RunID, now); errors.Is(err, errEnrollmentSuperseded) {
		if err := e.files.restore(); err != nil {
			return 0, 0, err
		}
		e.deny(ctx, "invalid_proof", now)
		return http.StatusForbidden, 0, nil
	} else if err != nil {
		// Commit may have succeeded even if its acknowledgement failed.
		// Reconcile the claim against the store on the next request.
		return 0, 0, err
	}
	if err := e.files.consume(claimed, id.Subject, now); err != nil {
		return 0, 0, err
	}
	return http.StatusSeeOther, 0, nil
}

func (e *Enrollment) initialized(ctx context.Context) (bool, error) {
	consumed, err := e.files.exists(consumedEnrollment)
	if err != nil || consumed {
		return consumed, err
	}
	ws, err := e.cfg.Workspaces.GetWorkspace(ctx, InitialWorkspaceID())
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return false, e.files.restore()
	case err != nil:
		return false, fmt.Errorf("check initial workspace: %w", err)
	}

	claimed, err := e.files.read(claimedEnrollment)
	if errors.Is(err, errNoEnrollment) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	audit, err := e.cfg.Audit.ListAudit(ctx, ws.ID, ports.AuditFilter{Since: ws.CreatedAt})
	if err != nil {
		return false, fmt.Errorf("look up owner enrollment audit: %w", err)
	}
	if !hasEnrollmentAudit(audit, ws.CreatedByUserID, claimed.RunID) {
		return false, errors.New("enrollment claim has no matching committed audit")
	}
	principals, err := e.cfg.Principals.ListPrincipals(ctx, ws.CreatedByUserID)
	if err != nil {
		return false, fmt.Errorf("look up enrolled principal: %w", err)
	}
	for _, p := range principals {
		id := domain.ExternalIdentity{Provider: p.Provider, Subject: p.ExternalSubject}
		if id.Provider == domain.ProviderTailscale && claimed.allows(id) {
			return true, e.files.consume(claimed, p.ExternalSubject, ws.CreatedAt)
		}
	}
	return false, errors.New("enrollment claim does not match the initial workspace owner")
}

func hasEnrollmentAudit(events []domain.AuditEvent, user domain.UserID, runID string) bool {
	for _, event := range events {
		if event.Action == enrollmentAction && event.Decision == domain.DecisionAllow &&
			event.ActorUserID == user && event.Source.EventID == runID {
			return true
		}
	}
	return false
}

func (e *Enrollment) createOwner(ctx context.Context, id domain.ExternalIdentity, runID string, now time.Time) error {
	ws := InitialWorkspaceID()
	ids := ports.RandomIDs{}
	user := ports.NewID[domain.UserID](ids)
	return e.cfg.InTx(ctx, func(ctx context.Context) error {
		err := e.cfg.Users.CreateUser(ctx, domain.User{ID: user, CreatedAt: now})
		if err != nil {
			return fmt.Errorf("create owner user: %w", err)
		}
		err = e.cfg.Principals.CreatePrincipal(ctx, domain.Principal{
			ID: ports.NewID[domain.PrincipalID](ids), UserID: user, Provider: id.Provider, ExternalSubject: id.Subject,
			DisplayName: id.DisplayName, LoginName: id.LoginName, ProfileUpdatedAt: now, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("create owner principal: %w", err)
		}
		// The fixed workspace key also prevents a second owner transaction
		// from committing if the initial workspace has since been created.
		err = e.cfg.Workspaces.CreateWorkspace(ctx, domain.Workspace{
			ID: ws, Name: "MuniBot", CreatedByUserID: user, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("create initial workspace: %w", err)
		}
		err = e.cfg.Memberships.PutMembership(ctx, domain.Membership{
			WorkspaceID: ws, UserID: user, Role: domain.RoleOwner, CreatedByUserID: user, CreatedAt: now,
		})
		if err != nil {
			return fmt.Errorf("create owner membership: %w", err)
		}
		event := enrollmentAudit(domain.DecisionAllow, "enrolled", now)
		event.WorkspaceID, event.ActorUserID, event.TargetID = ws, user, ws.String()
		event.Source.EventID = runID
		if err := e.cfg.Audit.AppendAudit(ctx, event); err != nil {
			return fmt.Errorf("audit owner enrollment: %w", err)
		}
		// If seed reissued during the transaction, leave the replacement
		// pending and roll back all four identity records.
		if newer, err := e.files.exists(pendingEnrollment); err != nil {
			return err
		} else if newer {
			return errEnrollmentSuperseded
		}
		return nil
	})
}

func (e *Enrollment) deny(ctx context.Context, reason string, now time.Time) {
	if err := e.cfg.Audit.AppendAudit(ctx, enrollmentAudit(domain.DecisionDeny, reason, now)); err != nil {
		slog.WarnContext(ctx, "could not audit enrollment denial", "reason", reason)
	}
}

const enrollmentAction = "identity.owner_enrollment"

func enrollmentAudit(decision domain.Decision, reason string, now time.Time) domain.AuditEvent {
	return domain.AuditEvent{
		ID: ports.NewID[domain.AuditEventID](ports.RandomIDs{}), Action: enrollmentAction,
		TargetType: "workspace", Decision: decision, ReasonCode: reason,
		Source: domain.SourceRef{Source: domain.SourceConsole, Key: "POST /enroll"}, OccurredAt: now,
	}
}

var _ Module = (*Enrollment)(nil)
