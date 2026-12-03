// Package validate integrates task results, validates a pinned candidate, and
// reconciles draft-only delivery. Call stages under a maintained job lease.
package validate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

type Store interface {
	ports.TxRunner
	Jobs() ports.JobRepository
	Plans() ports.PlanRepository
	Projects() ports.ProjectRepository
	Requests() ports.RequestRepository
	Subtasks() ports.SubtaskRepository
	Runs() ports.RunRepository
	Artifacts() ports.ArtifactRepository
	Deliveries() ports.DeliveryRepository
}

type Refs interface {
	ResolveRef(context.Context, domain.Repository, string) (string, error)
	UpdateRef(context.Context, domain.Repository, string, string, string) error
}

// Service has no worker dispatch authority. Queue, when supplied, must use
// the same transaction context as Store.
type Service struct {
	Store      Store
	Queue      ports.Queue
	Refs       Refs
	Git        Git
	Checks     CheckRunner
	Review     Reviewer
	Delivery   ports.GitHubDelivery
	Authorizer ports.Authorizer
	// Redact sanitizes untrusted output before it crosses a persistence or
	// provider boundary. It is required for validation.
	Redact func(string) string
	Clock  ports.Clock
	IDs    ports.IDGenerator
	Logger *slog.Logger
}

func JobBranch(id domain.JobID) string { return "munibot/job/" + id.String() }

// TaskBranch names a subtask branch: munibot/task/<job-id>/<subtask-id>, matching dispatch.
func TaskBranch(id domain.JobID, task string) string {
	return "munibot/task/" + id.String() + "/" + task
}

func precondition(code, message string) error {
	return domain.Permanent(domain.KindFailedPrecondition, code, message, nil)
}

func (s Service) clock() ports.Clock {
	if s.Clock != nil {
		return s.Clock
	}
	return ports.SystemClock{}
}

func (s Service) ids() ports.IDGenerator {
	if s.IDs != nil {
		return s.IDs
	}
	return ports.RandomIDs{}
}

func (s Service) load(ctx context.Context, fence domain.Fence) (domain.Job, error) {
	if fence.Key.Kind != "job" || fence.Key.WorkspaceID.IsZero() || fence.Token <= 0 {
		return domain.Job{}, precondition("job_fence_required", "a job lease is required")
	}
	id, err := domain.ParseID[domain.JobID](fence.Key.ID)
	if err != nil {
		return domain.Job{}, fmt.Errorf("resolve job lease target: %w", err)
	}
	j, err := s.Store.Jobs().GetJob(ctx, fence.Key.WorkspaceID, id)
	if err != nil {
		return domain.Job{}, fmt.Errorf("load job: %w", err)
	}
	return j, nil
}

func (s Service) project(ctx context.Context, j domain.Job) (domain.Project, error) {
	p, err := s.Store.Projects().GetProject(ctx, j.WorkspaceID, j.ProjectID)
	if err != nil {
		return domain.Project{}, fmt.Errorf("load trusted project: %w", err)
	}
	if p.Repository.ID <= 0 || p.Repository.ID != j.RepositoryID || p.Repository.InstallationID <= 0 ||
		p.Repository.Owner == "" || p.Repository.Name == "" || p.BaseRef == "" || p.BaseRef != j.BaseRef ||
		strings.TrimPrefix(p.BaseRef, "refs/heads/") == JobBranch(j.ID) {
		return domain.Project{}, precondition("target_mismatch", "project delivery target no longer matches the job")
	}
	return p, nil
}

func (s Service) plan(ctx context.Context, j domain.Job) (domain.Plan, error) {
	if j.PlanRevision <= 0 || !validSHA(j.BaseSHA) || !validSHA(j.HeadSHA) {
		return domain.Plan{}, precondition("candidate_incomplete", "candidate requires a plan and pinned Git commits")
	}
	approval, err := domain.ParseApprovalPolicy(string(j.Policy.Approval))
	if err != nil {
		return domain.Plan{}, fmt.Errorf("read snapshotted approval policy: %w", err)
	}
	if approval.RequiresGate(domain.GatePlan) && j.ApprovedPlanRevision != j.PlanRevision {
		return domain.Plan{}, precondition("plan_not_approved", "the current plan revision is not approved")
	}
	p, err := s.Store.Plans().GetPlan(ctx, j.WorkspaceID, j.ID, j.PlanRevision)
	if err != nil {
		return domain.Plan{}, fmt.Errorf("load accepted plan: %w", err)
	}
	if p.BaseSHA != j.BaseSHA || len(p.Document.Subtasks) == 0 {
		return domain.Plan{}, precondition("plan_base_mismatch", "accepted plan must match the pinned base and contain tasks")
	}
	return p, nil
}

func (s Service) update(ctx context.Context, j domain.Job, prior int64, fence domain.Fence, events ...domain.JobEvent) error {
	if err := s.Store.Jobs().UpdateJob(ctx, j, prior, fence, events...); err != nil {
		return fmt.Errorf("persist job checkpoint: %w", err)
	}
	if s.Queue != nil && len(events) > 0 {
		w := ports.Wakeup{Kind: ports.WakeNotify, WorkspaceID: j.WorkspaceID, OwnerID: j.OwnerID, TargetID: j.ID.String()}
		w.UniqueKey = fmt.Sprintf("%s:%s:%d", w.Kind, j.ID, j.EventSeq)
		wakes := []ports.Wakeup{w}
		if j.State == domain.JobAwaitingApproval {
			if !j.Gate.ExpiresAt.IsZero() {
				w.Kind, w.RunAt = ports.WakeGateExpire, j.Gate.ExpiresAt
			}
		} else if j.State.ActivePhase() {
			w.Kind = ports.WakeJobAdvance
		}
		if w.Kind != ports.WakeNotify {
			w.UniqueKey = fmt.Sprintf("%s:%s:%d", w.Kind, j.ID, j.EventSeq)
			wakes = append(wakes, w)
		}
		if err := s.Queue.Enqueue(ctx, wakes...); err != nil {
			return fmt.Errorf("enqueue phase wake-up: %w", err)
		}
	}
	return nil
}

func (s Service) transition(ctx context.Context, j *domain.Job, f domain.Fence, state domain.JobState, reason string) error {
	prior := j.Version
	if state == domain.JobBlocked {
		j.ResumePhase = j.State
	}
	ev, err := j.Transition(state, s.clock().Now(), reason, domain.UserID{})
	if err != nil {
		return fmt.Errorf("transition job: %w", err)
	}
	return s.update(ctx, *j, prior, f, ev)
}

func (s Service) artifact(ctx context.Context, j domain.Job, kind domain.ArtifactKind, ref, summary string, attrs map[string]string) error {
	a := domain.Artifact{
		ID: ports.NewID[domain.ArtifactID](s.ids()), Ownership: j.Ownership, JobID: j.ID,
		Kind: kind, Ref: ref, Summary: summary, Attributes: attrs, CreatedAt: s.clock().Now(),
	}
	if err := s.Store.Artifacts().CreateArtifact(ctx, a); err != nil {
		return fmt.Errorf("record %s artifact: %w", kind, err)
	}
	return nil
}

func (s Service) verifyHead(ctx context.Context, p domain.Project, j domain.Job) error {
	head, err := s.Refs.ResolveRef(ctx, p.Repository, JobBranch(j.ID))
	if err != nil {
		return fmt.Errorf("resolve job branch: %w", err)
	}
	if head != j.HeadSHA {
		return precondition("unexpected_job_head", "job branch does not match the recorded candidate")
	}
	return nil
}

func projectRevision(p domain.Project) string {
	// This struct comprises only values supported by encoding/json.
	b, _ := json.Marshal(struct {
		Repository domain.Repository
		Base       string
		Checks     []domain.Check
		OptIns     []string
		Extra      []string
	}{p.Repository, p.BaseRef, p.Checks, p.ProtectedPathOptIns, p.ExtraProtectedPaths})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
var taskKey = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)

func validSHA(s string) bool { return objectID.MatchString(s) && strings.Trim(s, "0") != "" }
