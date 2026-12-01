package domain

import "time"

// PlanSchemaVersion is the supported planner wire schema version.
const PlanSchemaVersion = 1

// SubtaskRole is a planner's suggested role for a subtask.
type SubtaskRole string

// Subtask roles.
const (
	SubtaskImplementation SubtaskRole = "implementation"
	SubtaskTest           SubtaskRole = "test"
	SubtaskDocumentation  SubtaskRole = "documentation"
)

// PlanDocument is the planner wire contract (docs/specs/orchestration.md
// Planner contract). JSON tags match the schema. Schema and semantic
// validation live in the planner, not here.
type PlanDocument struct {
	SchemaVersion int        `json:"schema_version"`
	Summary       string     `json:"summary"`
	Acceptance    []string   `json:"acceptance"`
	Subtasks      []PlanTask `json:"subtasks"`
}

// PlanTask is one subtask in a [PlanDocument]. ID matches
// ^[a-z][a-z0-9-]{0,47}$ and is unique within the job. OwnedPaths are
// literal repo-relative POSIX paths; a trailing "/" denotes a directory.
// Suggestions are hints, not authority.
type PlanTask struct {
	ID                string      `json:"id"`
	Title             string      `json:"title"`
	Instructions      string      `json:"instructions"`
	OwnedPaths        []string    `json:"owned_paths"`
	DependsOn         []string    `json:"depends_on"`
	Acceptance        []string    `json:"acceptance"`
	SuggestedProvider string      `json:"suggested_provider,omitempty"`
	SuggestedRole     SubtaskRole `json:"suggested_role,omitempty"`
}

// Plan is an immutable, validated plan revision, keyed by (JobID, Revision).
// Revisions start at 1. Only validated candidates are persisted.
type Plan struct {
	JobID JobID
	Ownership
	Revision       int
	Document       PlanDocument
	BaseSHA        string
	PlannerAttempt int
	CreatedAt      time.Time
}

// TaskState is a durable subtask state.
type TaskState string

// Subtask states.
const (
	TaskPending    TaskState = "pending"
	TaskRunning    TaskState = "running"
	TaskWaiting    TaskState = "waiting"
	TaskSucceeded  TaskState = "succeeded"
	TaskIntegrated TaskState = "integrated"
	TaskFailed     TaskState = "failed"
	TaskCancelled  TaskState = "cancelled"
)

var taskTransitions = map[TaskState][]TaskState{
	TaskPending:   {TaskRunning, TaskFailed, TaskCancelled},
	TaskRunning:   {TaskWaiting, TaskSucceeded, TaskPending, TaskFailed, TaskCancelled},
	TaskWaiting:   {TaskRunning, TaskPending, TaskFailed, TaskCancelled},
	TaskSucceeded: {TaskIntegrated, TaskPending, TaskFailed, TaskCancelled},
}

// Terminal reports whether the task state is final.
func (s TaskState) Terminal() bool {
	return s == TaskIntegrated || s == TaskFailed || s == TaskCancelled
}

// CanTransitionTask reports whether from → to is a legal subtask transition.
// Returning to pending schedules a retry (or an operator rerun after an
// integration conflict).
func CanTransitionTask(from, to TaskState) bool {
	for _, s := range taskTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// WorkerRoute names a worker selection. Values are the opaque identifiers
// defined by internal/workers (provider ID, transport, model, and a
// non-secret credential account reference); domain does not interpret them.
type WorkerRoute struct {
	Provider   string
	Transport  string
	Model      string
	AccountRef string
}

// Subtask is the durable record of one plan task or corrective task.
type Subtask struct {
	ID SubtaskID
	Ownership
	JobID JobID
	// Key is the plan task ID, unique across the job including corrective tasks.
	Key          string
	PlanRevision int
	// CorrectiveRound is 0 for plan tasks and 1..MaxCorrectiveRounds for fixes.
	CorrectiveRound int
	// Spec holds the task contract. Corrective tasks use the same shape.
	Spec    PlanTask
	State   TaskState
	Version int64
	// ParentSHA is the job head captured at claim; ResultSHA is the
	// integrated or candidate commit.
	ParentSHA string
	ResultSHA string
	Attempts  int
	Route     WorkerRoute
	// Reason is a safe reason code for waiting/failed/cancelled.
	Reason    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Transition moves the subtask to state to, bumping its Version.
func (s *Subtask) Transition(to TaskState, at time.Time, reason string) error {
	if !CanTransitionTask(s.State, to) {
		return Permanent(KindFailedPrecondition, "illegal_transition",
			"illegal task transition "+string(s.State)+" -> "+string(to), nil)
	}
	if to == TaskRunning && s.State == TaskPending {
		s.Attempts++
	}
	s.State = to
	s.Reason = reason
	s.Version++
	s.UpdatedAt = at
	return nil
}
