// Package planner asks a manager worker session for a plan and validates it
// against the v1 planner contract (docs/specs/orchestration.md, Planner
// contract). It builds the manager prompt, runs one read-only planning
// session per attempt through the worker contract, strictly parses the final
// answer, applies semantic and ownership checks, and allows one correction
// attempt per planning cycle. It does not persist plans or execute them.
package planner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/policy"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
)

// MaxAttempts is the number of planner sessions per planning cycle: the
// first answer plus one correction.
const MaxAttempts = 2

// Route is the already-selected manager route for the planning session.
type Route struct {
	Provider                   workers.ProviderID
	Transport                  workers.Transport
	Model                      string
	CredentialRef              workers.CredentialRef
	RequirePermissionMediation bool
}

// Input is everything one planning cycle needs. The caller has authorized
// the request and selected the route; the planner never chooses accounts.
type Input struct {
	Job     domain.Job
	Request domain.Request
	Project domain.Project
	Route   Route
	// Checkout is the absolute path of a read-only checkout of Job.BaseSHA.
	Checkout string
	// Guidance is repository guidance text (for example AGENTS.md). It is
	// untrusted.
	Guidance string
	// EligibleProviders are the verified provider IDs plans may suggest.
	EligibleProviders []string
	// AllowedPaths optionally restricts ownership roots (owned_paths format).
	AllowedPaths []string
	Limits       workers.ResourceLimits
	// PriorAttempts is the number of planner attempts already recorded for
	// the job, so attempt numbers and IDs stay unique across cycles.
	PriorAttempts int
	// Previous and Feedback are set for an authorized user revision request.
	Previous *domain.Plan
	Feedback string
}

// Correction is the safe context of a rejected answer given to the next
// attempt. Output is the rejected answer, wrapped as untrusted data.
type Correction struct {
	Issues []Issue
	Output string
}

// AttemptOutcome is the safe validation outcome of one planner attempt.
type AttemptOutcome struct {
	Attempt  int
	Accepted bool
	Issues   []Issue
	// SessionFailed marks an attempt whose session did not produce an answer.
	SessionFailed bool
	// CleanupUncertain is reported by the adapter when it could not confirm
	// that the session's local resources were released.
	CleanupUncertain bool
}

// Result holds the validated plan candidate and per-attempt outcomes.
type Result struct {
	// Plan is the immutable candidate, with Revision = Job.PlanRevision+1.
	Plan     domain.Plan
	Outcomes []AttemptOutcome
	// CleanupUncertain is true if any attempt's session reported uncertain
	// cleanup, on success or failure; the caller must reconcile resources.
	CleanupUncertain bool
}

// Planner runs planning sessions on one worker.
type Planner struct {
	Worker workers.Worker
	// Clock defaults to the system clock.
	Clock ports.Clock
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (p *Planner) clock() ports.Clock {
	if p.Clock == nil {
		return systemClock{}
	}
	return p.Clock
}

func (p *Planner) logger() *slog.Logger {
	if p.Logger == nil {
		return slog.Default()
	}
	return p.Logger
}

// Plan runs one planning cycle. A validated answer yields a candidate plan.
// Malformed or semantically invalid output gets one correction attempt; a
// second rejection returns a domain error with code "plan_invalid" that wraps
// a *ValidationError, and Result.Outcomes still reports both attempts.
// Session failures are returned wrapped (a *workers.Error stays reachable via
// errors.As) and do not consume the correction attempt. Context cancellation
// is checked before accepting a plan or starting a correction.
func (p *Planner) Plan(ctx context.Context, in Input) (Result, error) {
	if err := checkInput(in); err != nil {
		return Result{}, err
	}
	if p.Worker == nil {
		return Result{}, domain.Permanent(domain.KindInvalid, "planner_unconfigured", "planner has no worker", nil)
	}
	c := Constraints{
		Checkout:          in.Checkout,
		EligibleProviders: in.EligibleProviders,
		AllowedPaths:      in.AllowedPaths,
		ProtectedPaths:    in.Project.ExtraProtectedPaths,
		ProtectedOptIns:   in.Project.ProtectedPathOptIns,
	}
	log := p.logger().With(slog.String("job_id", in.Job.ID.String()))
	var res Result
	var correction *Correction
	for i := 1; i <= MaxAttempts; i++ {
		attempt := in.PriorAttempts + i
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("planner attempt %d: %w", attempt, err)
		}
		output, cleanupUncertain, err := p.runSession(ctx, in, attempt, BuildPrompt(in, correction))
		res.CleanupUncertain = res.CleanupUncertain || cleanupUncertain
		if err != nil {
			res.Outcomes = append(res.Outcomes, AttemptOutcome{Attempt: attempt, SessionFailed: true, CleanupUncertain: cleanupUncertain})
			log.Warn("planner session failed", slog.Int("attempt", attempt), slog.Bool("cleanup_uncertain", cleanupUncertain), slog.Any("error", err))
			return res, fmt.Errorf("planner attempt %d: %w", attempt, err)
		}
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("planner attempt %d: %w", attempt, err)
		}
		doc, err := Parse([]byte(output))
		if err == nil {
			err = Validate(doc, c)
		}
		var verr *ValidationError
		if err != nil && !errors.As(err, &verr) {
			return res, fmt.Errorf("planner attempt %d: validate: %w", attempt, err)
		}
		if verr == nil {
			res.Outcomes = append(res.Outcomes, AttemptOutcome{Attempt: attempt, Accepted: true, CleanupUncertain: cleanupUncertain})
			res.Plan = domain.Plan{
				JobID:          in.Job.ID,
				Ownership:      in.Job.Ownership,
				Revision:       in.Job.PlanRevision + 1,
				Document:       doc,
				BaseSHA:        in.Job.BaseSHA,
				PlannerAttempt: attempt,
				CreatedAt:      p.clock().Now(),
			}
			log.Info("plan accepted", slog.Int("attempt", attempt), slog.Int("revision", res.Plan.Revision),
				slog.Int("subtasks", len(doc.Subtasks)))
			return res, nil
		}
		res.Outcomes = append(res.Outcomes, AttemptOutcome{Attempt: attempt, Issues: verr.Issues, CleanupUncertain: cleanupUncertain})
		log.Warn("plan rejected", slog.Int("attempt", attempt), slog.Int("issues", len(verr.Issues)))
		correction = &Correction{Issues: verr.Issues}
		if len(output) <= MaxPlanBytes {
			correction.Output = output
		}
		if i == MaxAttempts {
			return res, domain.Permanent(domain.KindInvalid, "plan_invalid",
				"planner output was invalid after a correction attempt", verr)
		}
	}
	return res, nil
}

func checkInput(in Input) error {
	fail := func(msg string) error { return domain.Permanent(domain.KindInvalid, "planner_input_invalid", msg, nil) }
	switch {
	case in.Job.ID.IsZero() || in.Job.Ownership.Validate() != nil:
		return fail("planning requires a job with workspace and owner")
	case in.Job.BaseSHA == "":
		return fail("planning requires a pinned base SHA")
	case in.Request.WorkspaceID != in.Job.WorkspaceID || in.Project.WorkspaceID != in.Job.WorkspaceID:
		return fail("request, project and job workspaces differ")
	case !filepath.IsAbs(in.Checkout):
		return fail("planning requires an absolute checkout path")
	case in.Previous != nil && (in.Previous.JobID != in.Job.ID || in.Previous.Revision != in.Job.PlanRevision):
		return fail("previous plan is not the job's current revision")
	case in.Previous != nil && strings.TrimSpace(in.Feedback) == "":
		return fail("a revision request requires feedback")
	}
	return nil
}

// runSession starts one read-only manager session and returns its final
// answer. Permission requests are decided by the worker policy
// with the manager role, so writes are refused.
//
// The answer is the concatenated text of the final turn: all assistant
// messages after the last tool activity or permission request. Adapters may
// split one answer across events (each event is bounded by
// workers.MaxEventBytes, and headless adapters truncate text further), so
// concatenation lets a plan reach MaxPlanBytes. Accumulation stops just past
// MaxPlanBytes so Parse rejects oversized answers without unbounded memory.
// cleanupUncertain reflects the terminal result on success and failure.
func (p *Planner) runSession(ctx context.Context, in Input, attempt int, prompt string) (output string, cleanupUncertain bool, err error) {
	approval := workers.ApprovalMode(approvalOf(in))
	attemptID := workers.AttemptID(fmt.Sprintf("%s:plan:%d", in.Job.ID, attempt))
	req := workers.StartRequest{
		Provider:           in.Route.Provider,
		Transport:          in.Route.Transport,
		Model:              in.Route.Model,
		WorkspaceID:        workers.WorkspaceID(in.Job.WorkspaceID.String()),
		TaskID:             workers.TaskID(in.Job.ID.String() + ":plan"),
		AttemptID:          attemptID,
		WorkingDir:         in.Checkout,
		RepositoryRevision: in.Job.BaseSHA,
		Prompt:             prompt,
		Limits:             in.Limits,
		CredentialRef:      in.Route.CredentialRef,
		Policy: workers.PolicyContext{
			Role:                       workers.RoleManager,
			ApprovalMode:               approval,
			RequirePermissionMediation: in.Route.RequirePermissionMediation,
		},
	}
	sess, err := p.Worker.Start(ctx, req)
	if err != nil {
		return "", false, fmt.Errorf("start planning session: %w", err)
	}
	defer sess.Close()

	eval := policy.Evaluator{Logger: p.logger()}
	var answer strings.Builder
	newTurn := false
	var result *workers.SessionResult
	var denied error
	for ev := range sess.Events() {
		switch ev.Kind {
		case workers.EventAssistantMessage:
			if newTurn {
				answer.Reset()
				newTurn = false
			}
			if room := MaxPlanBytes + 1 - answer.Len(); room > 0 {
				answer.WriteString(ev.Text[:min(len(ev.Text), room)])
			}
		case workers.EventToolActivity:
			newTurn = true
		case workers.EventPermissionRequested:
			newTurn = true
			if ev.Permission == nil {
				continue
			}
			d := eval.Evaluate(policy.Request{
				Permission: *ev.Permission,
				Policy:     req.Policy,
				Task:       policy.TaskScope{AttemptID: string(attemptID), WorktreeRoot: in.Checkout},
				Project: policy.ProjectPolicy{
					ProtectedPaths:        in.Project.ExtraProtectedPaths,
					AllowedProtectedPaths: in.Project.ProtectedPathOptIns,
				},
				Now: p.clock().Now(),
			})
			respErr := sess.RespondPermission(ctx, ev.Permission.ID, d.WorkerDecision())
			if denied == nil && (d.FailsAttempt() || (respErr != nil && ev.Permission.Required)) {
				denied = domain.Permanent(domain.KindPermissionDenied, "planner_permission_denied",
					"planning session required a refused permission", respErr)
				_ = sess.Cancel(ctx, workers.CancelRequested)
			}
		case workers.EventSessionFinished:
			result = ev.Result
		}
	}
	if result != nil {
		cleanupUncertain = result.CleanupUncertain
	}
	if denied != nil {
		return "", cleanupUncertain, denied
	}
	if result == nil {
		return "", false, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Provider: in.Route.Provider,
			Transport: in.Route.Transport, Diagnostic: "planning session ended without a result"}
	}
	if result.Outcome != workers.OutcomeSuccess {
		if result.Error != nil {
			return "", cleanupUncertain, fmt.Errorf("planning session %s: %w", result.Outcome, result.Error)
		}
		return "", cleanupUncertain, &workers.Error{Kind: workers.ErrSessionFailed, Provider: in.Route.Provider,
			Transport: in.Route.Transport, Diagnostic: "planning session did not succeed"}
	}
	return answer.String(), cleanupUncertain, nil
}

func approvalOf(in Input) domain.ApprovalPolicy {
	if in.Job.Policy.Approval == "" {
		return domain.DefaultApprovalPolicy
	}
	return in.Job.Policy.Approval
}
