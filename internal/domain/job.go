package domain

import (
	"crypto/subtle"
	"time"
)

// JobState is a job lifecycle state (docs/specs/orchestration.md Lifecycle
// and gates).
type JobState string

// Job states.
const (
	JobReceived         JobState = "received"
	JobQueued           JobState = "queued"
	JobPlanning         JobState = "planning"
	JobAwaitingApproval JobState = "awaiting_approval"
	JobRunning          JobState = "running"
	JobValidating       JobState = "validating"
	JobPublishing       JobState = "publishing"
	JobCompleted        JobState = "completed"
	JobRejected         JobState = "rejected"
	JobBlocked          JobState = "blocked"
	JobFailed           JobState = "failed"
	JobCancelled        JobState = "cancelled"
)

// jobTransitions lists every legal state change. Any nonterminal state may
// also be cancelled; that is added in init.
var jobTransitions = map[JobState][]JobState{
	JobReceived: {JobQueued},
	// From queued the job resumes its recorded phase, or a retry recheck
	// finds a prerequisite missing (blocked) or permanent (failed).
	JobQueued:           {JobPlanning, JobRunning, JobValidating, JobPublishing, JobBlocked, JobFailed},
	JobPlanning:         {JobAwaitingApproval, JobRunning, JobQueued, JobBlocked, JobFailed},
	JobAwaitingApproval: {JobRunning, JobPublishing, JobRejected, JobPlanning, JobBlocked},
	JobRunning:          {JobValidating, JobQueued, JobBlocked, JobFailed},
	JobValidating:       {JobAwaitingApproval, JobPublishing, JobRunning, JobQueued, JobBlocked, JobFailed},
	JobPublishing:       {JobCompleted, JobQueued, JobBlocked, JobFailed},
	JobBlocked:          {JobQueued},
}

func init() {
	for from := range jobTransitions {
		jobTransitions[from] = append(jobTransitions[from], JobCancelled)
	}
}

// Valid reports whether s is a defined state.
func (s JobState) Valid() bool {
	switch s {
	case JobReceived, JobQueued, JobPlanning, JobAwaitingApproval, JobRunning, JobValidating,
		JobPublishing, JobCompleted, JobRejected, JobBlocked, JobFailed, JobCancelled:
		return true
	}
	return false
}

// Terminal reports whether s is final: completed, rejected, failed, or cancelled.
func (s JobState) Terminal() bool {
	switch s {
	case JobCompleted, JobRejected, JobFailed, JobCancelled:
		return true
	}
	return false
}

// ActivePhase reports whether s is a phase that runs work under a lease and
// can be resumed from queued: planning, running, validating, or publishing.
func (s JobState) ActivePhase() bool {
	switch s {
	case JobPlanning, JobRunning, JobValidating, JobPublishing:
		return true
	}
	return false
}

// CanTransition reports whether from → to is a legal job transition.
func CanTransition(from, to JobState) bool {
	for _, s := range jobTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// CancellationIntent records an accepted cancellation, independent of state.
type CancellationIntent struct {
	ActorUserID UserID
	Source      SourceRef
	Reason      string
	RequestedAt time.Time
}

// Job is the durable lifecycle record for one request. It inherits the
// request's ownership. Version increases on every persisted change and is
// used for compare-and-swap updates; EventSeq is the monotonic sequence of
// its [JobEvent]s.
type Job struct {
	ID JobID
	Ownership
	RequestID RequestID
	ProjectID ProjectID
	// Initiator is the immutable initiating actor; approvers and retry
	// actors are recorded on events, not here.
	Initiator Actor

	State    JobState
	Version  int64
	EventSeq int64

	// ResumePhase is the phase to start when leaving queued. EligibleAt is
	// the earliest time to do so (zero means now).
	ResumePhase JobState
	EligibleAt  time.Time
	// HoldReason is a safe reason code for blocked or waiting jobs.
	HoldReason string
	// FailureCode is a safe reason code for terminal failures.
	FailureCode string

	// RepositoryID and BaseRef are the delivery target snapshotted from the
	// project at intake.
	RepositoryID int64
	BaseRef      string
	BaseSHA      string
	// HeadSHA is the current head of munibot/job/<job-id>.
	HeadSHA string

	Policy       PolicySnapshot
	PlanRevision int
	Gate         *Gate
	// ApprovedPlanRevision is the plan revision approved through a plan
	// gate. ApprovedPublish is the candidate approved through a publish
	// gate. Approvals apply only while they match [Job.Candidate].
	ApprovedPlanRevision int
	ApprovedPublish      *GateBinding
	Cancellation         *CancellationIntent

	TransientRetries int
	CorrectiveRounds int

	CreatedAt time.Time
	UpdatedAt time.Time
}

// JobEvent is a versioned, append-only record of a job transition, committed
// in the same transaction as the job update.
type JobEvent struct {
	JobID JobID
	Ownership
	Seq  int64
	From JobState
	To   JobState
	// Reason is a safe reason code.
	Reason string
	// ActorUserID is the human behind the transition, if any.
	ActorUserID UserID
	// GateKind and Decision are set for gate decisions.
	GateKind GateKind
	Decision GateDecision
	// Cancellation is set on the event that records a cancellation intent.
	Cancellation *CancellationIntent
	At           time.Time
}

// MaxCorrectiveRounds bounds validation fix rounds per job.
const MaxCorrectiveRounds = 2

// NewJob creates a job in the received state for an accepted request,
// snapshotting the project's repository, base ref, and policy.
func NewJob(id JobID, req Request, initiator Actor, project Project, at time.Time) (Job, error) {
	if err := req.Validate(); err != nil {
		return Job{}, err
	}
	if id.IsZero() {
		return Job{}, Permanent(KindInvalid, "job_incomplete", "job requires id", nil)
	}
	if err := initiator.Validate(); err != nil {
		return Job{}, err
	}
	if initiator.WorkspaceID != req.WorkspaceID {
		return Job{}, Permanent(KindInvalid, "workspace_mismatch", "initiator and request workspace differ", nil)
	}
	if project.ID != req.ProjectID || project.WorkspaceID != req.WorkspaceID {
		return Job{}, Permanent(KindInvalid, "project_mismatch", "project does not match the request", nil)
	}
	if project.Repository.ID == 0 || project.BaseRef == "" {
		return Job{}, Permanent(KindInvalid, "project_incomplete", "project requires a repository and base ref", nil)
	}
	policy := project.Policy
	if _, err := ParseApprovalPolicy(string(policy.Approval)); err != nil || policy.Approval == "" {
		return Job{}, Permanent(KindInvalid, "unknown_policy", "job requires a known approval policy", err)
	}
	return Job{
		ID:           id,
		Ownership:    req.Ownership,
		RequestID:    req.ID,
		ProjectID:    req.ProjectID,
		Initiator:    initiator,
		State:        JobReceived,
		Version:      1,
		ResumePhase:  JobPlanning,
		RepositoryID: project.Repository.ID,
		BaseRef:      project.BaseRef,
		Policy:       policy,
		CreatedAt:    at,
		UpdatedAt:    at,
	}, nil
}

// CancellationPending reports whether a cancellation was accepted for a
// nonterminal job.
func (j *Job) CancellationPending() bool { return j.Cancellation != nil && !j.State.Terminal() }

// Candidate returns the job's current gate binding inputs.
func (j *Job) Candidate() GateBinding {
	return GateBinding{
		PlanRevision:     j.PlanRevision,
		ValidatedHeadSHA: j.HeadSHA,
		RepositoryID:     j.RepositoryID,
		BaseRef:          j.BaseRef,
	}
}

// planApproved reports whether the current plan revision may run.
func (j *Job) planApproved() bool {
	return !j.Policy.Approval.RequiresGate(GatePlan) ||
		(j.PlanRevision > 0 && j.ApprovedPlanRevision == j.PlanRevision)
}

// publishApproved reports whether the current candidate may publish.
func (j *Job) publishApproved() bool {
	return !j.Policy.Approval.RequiresGate(GatePublish) ||
		(j.ApprovedPublish != nil && j.ApprovedPublish.Matches(GatePublish, j.Candidate()))
}

func precondition(code, msg string) error { return Permanent(KindFailedPrecondition, code, msg, nil) }

// Transition moves the job to state to and returns the event to persist.
// It enforces the transition table and these invariants:
//   - with cancellation pending, only cancelled, blocked, or failed are allowed;
//   - leaving queued must start the recorded ResumePhase (or block/fail/cancel),
//     and an active phase cannot start before EligibleAt;
//   - awaiting_approval is entered only through [Job.OpenGate] and left
//     for an active or terminal outcome only through [Job.DecideGate];
//   - running requires an approved current plan revision when the policy
//     has a plan gate, and publishing requires an approved current candidate
//     when the policy has a publish gate;
//   - entering queued requires ResumePhase to be an active phase.
//
// reason is a safe reason code; for blocked it becomes HoldReason, for
// failed it becomes FailureCode.
func (j *Job) Transition(to JobState, at time.Time, reason string, actor UserID) (JobEvent, error) {
	if j.State == JobAwaitingApproval && to != JobBlocked && to != JobCancelled {
		return JobEvent{}, precondition("gate_decision_required", "leaving awaiting_approval requires a gate decision")
	}
	return j.transition(to, at, reason, actor)
}

func (j *Job) transition(to JobState, at time.Time, reason string, actor UserID) (JobEvent, error) {
	from := j.State
	if !CanTransition(from, to) {
		return JobEvent{}, precondition("illegal_transition", "illegal job transition "+string(from)+" -> "+string(to))
	}
	if j.CancellationPending() && to != JobCancelled && to != JobBlocked && to != JobFailed {
		return JobEvent{}, precondition("cancellation_pending", "job has a pending cancellation")
	}
	if from == JobQueued && to.ActivePhase() {
		if to != j.ResumePhase {
			return JobEvent{}, precondition("wrong_resume_phase", "queued job must resume "+string(j.ResumePhase))
		}
		if at.Before(j.EligibleAt) {
			return JobEvent{}, precondition("not_yet_eligible", "queued job is not eligible until "+j.EligibleAt.Format(time.RFC3339))
		}
	}
	if to == JobAwaitingApproval && j.Gate == nil {
		return JobEvent{}, precondition("no_gate", "awaiting_approval requires an open gate")
	}
	if to == JobRunning && !j.planApproved() {
		return JobEvent{}, precondition("plan_not_approved", "the current plan revision is not approved")
	}
	if to == JobPublishing && !j.publishApproved() {
		return JobEvent{}, precondition("publish_not_approved", "the current candidate is not approved for publication")
	}
	if to == JobQueued && !j.ResumePhase.ActivePhase() {
		return JobEvent{}, precondition("no_resume_phase", "queued requires a resume phase")
	}

	if from == JobAwaitingApproval {
		j.Gate = nil
	}
	if from == JobBlocked {
		j.HoldReason = ""
	}
	if from == JobQueued {
		j.EligibleAt = time.Time{}
		j.HoldReason = ""
	}
	switch to {
	case JobBlocked:
		j.HoldReason = reason
	case JobFailed:
		j.FailureCode = reason
	}
	j.State = to
	return j.record(JobEvent{From: from, To: to, Reason: reason, ActorUserID: actor, At: at}), nil
}

// record bumps Version and EventSeq and completes ev.
func (j *Job) record(ev JobEvent) JobEvent {
	j.Version++
	j.EventSeq++
	j.UpdatedAt = ev.At
	ev.JobID, ev.Ownership, ev.Seq = j.ID, j.Ownership, j.EventSeq
	return ev
}

// Requeue records the phase to resume and when, then transitions to queued.
// Use it for retries, capacity waits, and quota waits with a known reset.
func (j *Job) Requeue(phase JobState, eligibleAt, at time.Time, reason string, actor UserID) (JobEvent, error) {
	if !phase.ActivePhase() {
		return JobEvent{}, Permanent(KindInvalid, "invalid_resume_phase", "resume phase must be an active phase", nil)
	}
	if !CanTransition(j.State, JobQueued) {
		return JobEvent{}, precondition("illegal_transition", "illegal job transition "+string(j.State)+" -> queued")
	}
	prevPhase, prevEligible, prevHold := j.ResumePhase, j.EligibleAt, j.HoldReason
	j.ResumePhase = phase
	ev, err := j.Transition(JobQueued, at, reason, actor)
	if err != nil {
		j.ResumePhase, j.EligibleAt, j.HoldReason = prevPhase, prevEligible, prevHold
		return JobEvent{}, err
	}
	j.EligibleAt = eligibleAt
	j.HoldReason = reason
	return ev, nil
}

// NextAfterPlanning returns the state after a valid plan is accepted.
func (j *Job) NextAfterPlanning() JobState {
	if !j.planApproved() {
		return JobAwaitingApproval
	}
	return JobRunning
}

// NextAfterValidation returns the state after checks and review pass.
func (j *Job) NextAfterValidation() JobState {
	if !j.publishApproved() {
		return JobAwaitingApproval
	}
	return JobPublishing
}

// OpenGate opens a gate of kind with a fresh one-use token, bound to the
// job's current [Job.Candidate], and moves the job to awaiting_approval. A
// plan gate opens from planning and requires PlanRevision; a publish gate
// opens from validating and requires the full binding. The policy snapshot
// must require the gate. A positive policy GateTimeout sets ExpiresAt.
func (j *Job) OpenGate(kind GateKind, token string, at time.Time) (JobEvent, error) {
	if !j.Policy.Approval.RequiresGate(kind) {
		return JobEvent{}, precondition("gate_not_required", "policy does not require this gate")
	}
	if token == "" {
		return JobEvent{}, Permanent(KindInvalid, "gate_token_required", "gate requires a token", nil)
	}
	want := JobPlanning
	if kind == GatePublish {
		want = JobValidating
	}
	if j.State != want {
		return JobEvent{}, precondition("illegal_transition", string(kind)+" gate cannot open from "+string(j.State))
	}
	g := Gate{Kind: kind, Token: token, GateBinding: j.Candidate(), OpenedAt: at}
	if kind == GatePlan {
		g.GateBinding = GateBinding{PlanRevision: j.PlanRevision}
	}
	if !g.GateBinding.Matches(kind, g.GateBinding) {
		return JobEvent{}, Permanent(KindInvalid, "gate_binding_incomplete", "gate requires a complete binding", nil)
	}
	if j.Policy.GateTimeout > 0 {
		g.ExpiresAt = at.Add(j.Policy.GateTimeout)
	}
	j.Gate = &g
	ev, err := j.transition(JobAwaitingApproval, at, "gate_opened", UserID{})
	if err != nil {
		j.Gate = nil
		return JobEvent{}, err
	}
	ev.GateKind = kind
	return ev, nil
}

// CheckGate validates a decision against the open gate without changing the
// job. It fails with KindFailedPrecondition and code no_open_gate,
// stale_gate_token, gate_binding_stale, gate_expired, cancellation_pending,
// or revise_not_allowed.
func (j *Job) CheckGate(kind GateKind, token string, decision GateDecision, now time.Time) error {
	switch decision {
	case GateApprove, GateReject, GateRevise:
	default:
		return Permanent(KindInvalid, "unknown_decision", "unknown gate decision", nil)
	}
	if j.State != JobAwaitingApproval || j.Gate == nil || j.Gate.Kind != kind {
		return precondition("no_open_gate", "no matching open gate")
	}
	if subtle.ConstantTimeCompare([]byte(j.Gate.Token), []byte(token)) != 1 {
		return precondition("stale_gate_token", "gate token is stale or foreign")
	}
	if !j.Gate.GateBinding.Matches(kind, j.Candidate()) {
		return precondition("gate_binding_stale", "a bound input changed after the gate opened")
	}
	if j.Gate.Expired(now) {
		return precondition("gate_expired", "gate has expired")
	}
	if j.CancellationPending() {
		return precondition("cancellation_pending", "job has a pending cancellation")
	}
	if decision == GateRevise && kind != GatePlan {
		return precondition("revise_not_allowed", "only a plan gate accepts revision")
	}
	return nil
}

// DecideGate applies a validated decision to the open gate and returns the
// event to persist. Approve records the approval for the gate's binding and
// moves a plan gate to running or a publish gate to publishing; reject
// moves to rejected; revise returns a plan gate to planning. now is the
// database time used for expiry.
func (j *Job) DecideGate(kind GateKind, token string, decision GateDecision, now time.Time, actor UserID) (JobEvent, error) {
	if err := j.CheckGate(kind, token, decision, now); err != nil {
		return JobEvent{}, err
	}
	saved := *j
	var to JobState
	switch {
	case decision == GateReject:
		to = JobRejected
	case decision == GateRevise:
		to = JobPlanning
	case kind == GatePlan:
		j.ApprovedPlanRevision = j.Gate.PlanRevision
		to = JobRunning
	default:
		b := j.Gate.GateBinding
		j.ApprovedPublish = &b
		to = JobPublishing
	}
	ev, err := j.transition(to, now, "gate_"+string(decision), actor)
	if err != nil {
		*j = saved
		return JobEvent{}, err
	}
	ev.GateKind, ev.Decision = kind, decision
	return ev, nil
}

// ExpireGate handles a gate timeout wake-up at database time now. If the
// open gate has expired it is invalidated and a policy-driven cancellation
// with reason approval_timeout is recorded; normal cleanup then reaches
// cancelled. It returns false without change when no expired gate is open,
// so a stale wake-up is harmless.
func (j *Job) ExpireGate(now time.Time) (JobEvent, bool) {
	if j.State != JobAwaitingApproval || j.Gate == nil || !j.Gate.Expired(now) || j.Cancellation != nil {
		return JobEvent{}, false
	}
	j.Gate = nil
	return j.RequestCancel(CancellationIntent{
		Source:      SourceRef{Source: SourceSystem, Key: "approval_timeout:" + j.ID.String()},
		Reason:      "approval_timeout",
		RequestedAt: now,
	})
}

// RequestCancel records the first cancellation intent and returns the
// sequenced event that carries it. It returns false without change when the
// job is terminal or already has an intent.
func (j *Job) RequestCancel(intent CancellationIntent) (JobEvent, bool) {
	if j.State.Terminal() || j.Cancellation != nil {
		return JobEvent{}, false
	}
	j.Cancellation = &intent
	reason := intent.Reason
	if reason == "" {
		reason = "cancel_requested"
	}
	c := intent
	return j.record(JobEvent{
		From: j.State, To: j.State, Reason: reason, ActorUserID: intent.ActorUserID,
		Cancellation: &c, At: intent.RequestedAt,
	}), true
}
