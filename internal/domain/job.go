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

	BaseRef string
	BaseSHA string
	// HeadSHA is the current head of munibot/job/<job-id>.
	HeadSHA string

	Policy       PolicySnapshot
	PlanRevision int
	Gate         *Gate
	Cancellation *CancellationIntent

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
	At          time.Time
}

// MaxCorrectiveRounds bounds validation fix rounds per job.
const MaxCorrectiveRounds = 2

// NewJob creates a job in the received state for an accepted request.
func NewJob(id JobID, req Request, initiator Actor, policy PolicySnapshot, baseRef string, at time.Time) (Job, error) {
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
	if _, err := ParseApprovalPolicy(string(policy.Approval)); err != nil || policy.Approval == "" {
		return Job{}, Permanent(KindInvalid, "unknown_policy", "job requires a known approval policy", err)
	}
	return Job{
		ID:          id,
		Ownership:   req.Ownership,
		RequestID:   req.ID,
		ProjectID:   req.ProjectID,
		Initiator:   initiator,
		State:       JobReceived,
		Version:     1,
		ResumePhase: JobPlanning,
		BaseRef:     baseRef,
		Policy:      policy,
		CreatedAt:   at,
		UpdatedAt:   at,
	}, nil
}

// CancellationPending reports whether a cancellation was accepted for a
// nonterminal job.
func (j *Job) CancellationPending() bool { return j.Cancellation != nil && !j.State.Terminal() }

// Transition moves the job to state to and returns the event to persist.
// It enforces the transition table and these invariants:
//   - with cancellation pending, only cancelled, blocked, or failed are allowed;
//   - leaving queued must start the recorded ResumePhase (or block/fail/cancel);
//   - awaiting_approval is entered only through [Job.OpenGate];
//   - entering queued requires ResumePhase to be an active phase.
//
// reason is a safe reason code; for blocked it becomes HoldReason, for
// failed it becomes FailureCode.
func (j *Job) Transition(to JobState, at time.Time, reason string, actor UserID) (JobEvent, error) {
	from := j.State
	if !CanTransition(from, to) {
		return JobEvent{}, Permanent(KindFailedPrecondition, "illegal_transition",
			"illegal job transition "+string(from)+" -> "+string(to), nil)
	}
	if j.CancellationPending() && to != JobCancelled && to != JobBlocked && to != JobFailed {
		return JobEvent{}, Permanent(KindFailedPrecondition, "cancellation_pending", "job has a pending cancellation", nil)
	}
	if from == JobQueued && to.ActivePhase() && to != j.ResumePhase {
		return JobEvent{}, Permanent(KindFailedPrecondition, "wrong_resume_phase",
			"queued job must resume "+string(j.ResumePhase), nil)
	}
	if to == JobAwaitingApproval && j.Gate == nil {
		return JobEvent{}, Permanent(KindFailedPrecondition, "no_gate", "awaiting_approval requires an open gate", nil)
	}
	if to == JobQueued && !j.ResumePhase.ActivePhase() {
		return JobEvent{}, Permanent(KindFailedPrecondition, "no_resume_phase", "queued requires a resume phase", nil)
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
	j.Version++
	j.EventSeq++
	j.UpdatedAt = at
	return JobEvent{
		JobID: j.ID, Ownership: j.Ownership, Seq: j.EventSeq,
		From: from, To: to, Reason: reason, ActorUserID: actor, At: at,
	}, nil
}

// Requeue records the phase to resume and when, then transitions to queued.
// Use it for retries, capacity waits, and quota waits with a known reset.
func (j *Job) Requeue(phase JobState, eligibleAt, at time.Time, reason string, actor UserID) (JobEvent, error) {
	if !phase.ActivePhase() {
		return JobEvent{}, Permanent(KindInvalid, "invalid_resume_phase", "resume phase must be an active phase", nil)
	}
	if !CanTransition(j.State, JobQueued) {
		return JobEvent{}, Permanent(KindFailedPrecondition, "illegal_transition",
			"illegal job transition "+string(j.State)+" -> queued", nil)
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
	if j.Policy.Approval.RequiresGate(GatePlan) {
		return JobAwaitingApproval
	}
	return JobRunning
}

// NextAfterValidation returns the state after checks and review pass.
func (j *Job) NextAfterValidation() JobState {
	if j.Policy.Approval.RequiresGate(GatePublish) {
		return JobAwaitingApproval
	}
	return JobPublishing
}

// OpenGate opens gate g and moves the job to awaiting_approval. A plan gate
// opens from planning; a publish gate opens from validating. The policy
// snapshot must require the gate. A positive policy GateTimeout sets
// g.ExpiresAt.
func (j *Job) OpenGate(g Gate, at time.Time) (JobEvent, error) {
	if !j.Policy.Approval.RequiresGate(g.Kind) {
		return JobEvent{}, Permanent(KindFailedPrecondition, "gate_not_required", "policy does not require this gate", nil)
	}
	if g.Token == "" {
		return JobEvent{}, Permanent(KindInvalid, "gate_token_required", "gate requires a token", nil)
	}
	want := JobPlanning
	if g.Kind == GatePublish {
		want = JobValidating
		if g.ValidatedHeadSHA == "" || g.RepositoryID == 0 || g.BaseRef == "" {
			return JobEvent{}, Permanent(KindInvalid, "gate_binding_incomplete", "publish gate requires head SHA, repository, and base ref", nil)
		}
	}
	if j.State != want {
		return JobEvent{}, Permanent(KindFailedPrecondition, "illegal_transition",
			string(g.Kind)+" gate cannot open from "+string(j.State), nil)
	}
	if g.PlanRevision == 0 {
		g.PlanRevision = j.PlanRevision
	}
	g.OpenedAt = at
	if j.Policy.GateTimeout > 0 {
		g.ExpiresAt = at.Add(j.Policy.GateTimeout)
	}
	j.Gate = &g
	ev, err := j.Transition(JobAwaitingApproval, at, "gate_opened", UserID{})
	if err != nil {
		j.Gate = nil
	}
	return ev, err
}

// CheckGate validates a decision against the open gate without changing the
// job. It fails with KindFailedPrecondition and code no_open_gate,
// stale_gate_token, gate_expired, or revise_not_allowed.
func (j *Job) CheckGate(kind GateKind, token string, decision GateDecision, now time.Time) error {
	switch decision {
	case GateApprove, GateReject, GateRevise:
	default:
		return Permanent(KindInvalid, "unknown_decision", "unknown gate decision", nil)
	}
	if j.State != JobAwaitingApproval || j.Gate == nil || j.Gate.Kind != kind {
		return Permanent(KindFailedPrecondition, "no_open_gate", "no matching open gate", nil)
	}
	if subtle.ConstantTimeCompare([]byte(j.Gate.Token), []byte(token)) != 1 {
		return Permanent(KindFailedPrecondition, "stale_gate_token", "gate token is stale or foreign", nil)
	}
	if j.Gate.Expired(now) {
		return Permanent(KindFailedPrecondition, "gate_expired", "gate has expired", nil)
	}
	if decision == GateRevise && kind != GatePlan {
		return Permanent(KindFailedPrecondition, "revise_not_allowed", "only a plan gate accepts revision", nil)
	}
	return nil
}

// RequestCancel records the first cancellation intent. It returns false
// without change when the job is terminal or already has an intent.
func (j *Job) RequestCancel(intent CancellationIntent) bool {
	if j.State.Terminal() || j.Cancellation != nil {
		return false
	}
	j.Cancellation = &intent
	j.Version++
	j.UpdatedAt = intent.RequestedAt
	return true
}
