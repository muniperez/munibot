package seed

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// EventType identifies a journal event.
type EventType string

// Journal event types.
const (
	EventPlanned          EventType = "planned"
	EventApproved         EventType = "approved"
	EventStateChanged     EventType = "state_changed"
	EventStageStarted     EventType = "stage_started"
	EventStageSucceeded   EventType = "stage_succeeded"
	EventStageFailed      EventType = "stage_failed"
	EventStageNeedsOp     EventType = "stage_needs_operator"
	EventOutputRecorded   EventType = "output_recorded"
	EventResourceRecorded EventType = "resource_recorded"
)

// StageStatus is the last recorded status of a stage.
type StageStatus string

// Stage statuses.
const (
	StagePending       StageStatus = "pending"
	StageStarted       StageStatus = "started"
	StageSucceeded     StageStatus = "succeeded"
	StageFailed        StageStatus = "failed"
	StageNeedsOperator StageStatus = "needs_operator"
)

// ResourceRef is a provider resource attributed to a run.
type ResourceRef struct {
	Stage      string `json:"stage"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	ExternalID string `json:"external_id"`
	// Created is true when this run created the resource, as opposed to
	// reusing a pre-existing one. Only created resources are candidates for
	// a future destroy plan.
	Created bool `json:"created"`
}

// Event is one append-only journal record. Events never contain secret
// values; errors and outputs are redacted before they are appended.
type Event struct {
	Seq     int64     `json:"seq"`
	Time    time.Time `json:"time"`
	RunID   string    `json:"run_id"`
	Type    EventType `json:"type"`
	State   State     `json:"state,omitempty"`
	Stage   string    `json:"stage,omitempty"`
	Attempt int       `json:"attempt,omitempty"`
	// Reconciled marks a stage success established by Check without Apply.
	Reconciled bool         `json:"reconciled,omitempty"`
	Plan       *Plan        `json:"plan,omitempty"`
	Digest     Digest       `json:"digest,omitempty"`
	Actor      string       `json:"actor,omitempty"`
	Key        string       `json:"key,omitempty"`
	Value      string       `json:"value,omitempty"`
	Resource   *ResourceRef `json:"resource,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// Journal is durable, append-only storage of run events.
type Journal interface {
	// Append assigns the next sequence number to ev and persists it durably
	// before returning.
	Append(ctx context.Context, ev Event) (Event, error)
	// Events returns all events of a run in sequence order, or
	// ErrRunNotFound.
	Events(ctx context.Context, runID string) ([]Event, error)
	// Runs returns the IDs of all journaled runs.
	Runs(ctx context.Context) ([]string, error)
	// Lock acquires an exclusive lock on runID shared across processes. It
	// fails fast with ErrRunLocked if another holder has it. The returned
	// function releases the lock.
	Lock(ctx context.Context, runID string) (unlock func() error, err error)
}

// MemoryJournal is an in-memory [Journal] for tests.
type MemoryJournal struct {
	mu     sync.Mutex
	runs   map[string][]Event
	locked map[string]bool
}

// NewMemoryJournal returns an empty in-memory journal.
func NewMemoryJournal() *MemoryJournal {
	return &MemoryJournal{runs: map[string][]Event{}, locked: map[string]bool{}}
}

// Lock implements [Journal] within one process.
func (j *MemoryJournal) Lock(_ context.Context, runID string) (func() error, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.locked[runID] {
		return nil, fmt.Errorf("%w: %s", ErrRunLocked, runID)
	}
	j.locked[runID] = true
	return func() error {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.locked, runID)
		return nil
	}, nil
}

// Append implements [Journal].
func (j *MemoryJournal) Append(_ context.Context, ev Event) (Event, error) {
	if err := ValidateRunID(ev.RunID); err != nil {
		return Event{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	ev.Seq = int64(len(j.runs[ev.RunID]) + 1)
	j.runs[ev.RunID] = append(j.runs[ev.RunID], ev)
	return ev, nil
}

// Events implements [Journal].
func (j *MemoryJournal) Events(_ context.Context, runID string) ([]Event, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	evs, ok := j.runs[runID]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	return slices.Clone(evs), nil
}

// Runs implements [Journal].
func (j *MemoryJournal) Runs(_ context.Context) ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	ids := make([]string, 0, len(j.runs))
	for id := range j.runs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// StageRecord is the replayed status of one stage.
type StageRecord struct {
	Name       string      `json:"name"`
	Phase      State       `json:"phase"`
	Status     StageStatus `json:"status"`
	Attempts   int         `json:"attempts"`
	Reconciled bool        `json:"reconciled,omitempty"`
	LastError  string      `json:"last_error,omitempty"`
	UpdatedAt  time.Time   `json:"updated_at,omitzero"`
}

// Approval records an explicit operator approval of a digest. It is not
// cryptographic proof of a human's identity.
type Approval struct {
	Digest Digest    `json:"digest"`
	Actor  string    `json:"actor,omitempty"`
	At     time.Time `json:"at"`
}

// Run is the state of a seed run reconstructed from its journal.
type Run struct {
	ID        string            `json:"id"`
	State     State             `json:"state"`
	Plan      *Plan             `json:"plan"`
	Digest    Digest            `json:"digest"`
	Approval  *Approval         `json:"approval,omitempty"`
	Stages    []StageRecord     `json:"stages"`
	Outputs   map[string]string `json:"outputs,omitempty"`
	Resources []ResourceRef     `json:"resources,omitempty"`
	LastError string            `json:"last_error,omitempty"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// Stage returns the record for name.
func (r *Run) Stage(name string) *StageRecord {
	for i := range r.Stages {
		if r.Stages[i].Name == name {
			return &r.Stages[i]
		}
	}
	return nil
}

// CreatedResources returns resources this run created and still attributes
// to itself.
func (r *Run) CreatedResources() []ResourceRef {
	var out []ResourceRef
	for _, res := range r.Resources {
		if res.Created {
			out = append(out, res)
		}
	}
	return out
}

// Replay reconstructs a run from its events. It validates sequence numbers,
// run identity, event payloads, and lifecycle transitions, and returns a
// [*CorruptJournalError] for any inconsistency.
func Replay(events []Event) (*Run, error) {
	if len(events) == 0 {
		return nil, ErrRunNotFound
	}
	runID := events[0].RunID
	corrupt := func(ev Event, format string, args ...any) error {
		return &CorruptJournalError{RunID: runID, Seq: ev.Seq, Reason: fmt.Sprintf(format, args...)}
	}
	r := &Run{ID: runID, State: StateDraft, Outputs: map[string]string{}}
	for i, ev := range events {
		if ev.Seq != int64(i+1) {
			return nil, corrupt(ev, "sequence %d at position %d", ev.Seq, i+1)
		}
		if ev.RunID != runID {
			return nil, corrupt(ev, "run id %q does not match %q", ev.RunID, runID)
		}
		if (i == 0) != (ev.Type == EventPlanned) {
			return nil, corrupt(ev, "planned event must be first and only once, got %q", ev.Type)
		}
		r.UpdatedAt = ev.Time
		switch ev.Type {
		case EventPlanned:
			if ev.Plan == nil || ev.Digest == "" || ev.Plan.RunID != runID {
				return nil, corrupt(ev, "planned event without matching plan and digest")
			}
			r.Plan, r.Digest, r.State = ev.Plan, ev.Digest, StatePlanned
			for _, s := range ev.Plan.Stages {
				r.Stages = append(r.Stages, StageRecord{Name: s.Name, Phase: s.Phase, Status: StagePending})
			}
		case EventApproved:
			if ev.Digest != r.Digest || !CanTransition(r.State, StateApproved) {
				return nil, corrupt(ev, "approval of digest %q in state %s", ev.Digest, r.State)
			}
			r.Approval = &Approval{Digest: ev.Digest, Actor: ev.Actor, At: ev.Time}
			r.State = StateApproved
		case EventStateChanged:
			if !CanTransition(r.State, ev.State) {
				return nil, corrupt(ev, "invalid transition %s → %s", r.State, ev.State)
			}
			r.State = ev.State
			if ev.Error != "" {
				r.LastError = ev.Error
			}
		case EventStageStarted, EventStageSucceeded, EventStageFailed, EventStageNeedsOp:
			s := r.Stage(ev.Stage)
			if s == nil {
				return nil, corrupt(ev, "event for unknown stage %q", ev.Stage)
			}
			if !r.State.IsPhase() {
				return nil, corrupt(ev, "stage event in state %s", r.State)
			}
			s.UpdatedAt = ev.Time
			switch ev.Type {
			case EventStageStarted:
				if ev.Attempt <= s.Attempts {
					return nil, corrupt(ev, "stage %q attempt %d does not follow %d", ev.Stage, ev.Attempt, s.Attempts)
				}
				s.Status, s.Attempts = StageStarted, ev.Attempt
			case EventStageSucceeded:
				s.Status, s.Reconciled, s.LastError = StageSucceeded, ev.Reconciled, ""
			case EventStageFailed, EventStageNeedsOp:
				s.Status, s.LastError = StageFailed, ev.Error
				if ev.Type == EventStageNeedsOp {
					s.Status = StageNeedsOperator
				}
				// A final failure carries the resulting run state in the same
				// record so a torn write cannot leave it half-applied.
				if ev.State != "" {
					if !CanTransition(r.State, ev.State) {
						return nil, corrupt(ev, "invalid transition %s → %s", r.State, ev.State)
					}
					r.State, r.LastError = ev.State, ev.Error
				}
			}
		case EventOutputRecorded:
			if ev.Key == "" || !canRecord(r.State) {
				return nil, corrupt(ev, "output event without key or outside a phase")
			}
			r.Outputs[ev.Key] = ev.Value
		case EventResourceRecorded:
			if ev.Resource == nil || ev.Resource.Kind == "" || ev.Resource.ExternalID == "" || !canRecord(r.State) {
				return nil, corrupt(ev, "resource event without resource or outside a phase")
			}
			r.Resources = upsertResource(r.Resources, *ev.Resource)
		default:
			return nil, corrupt(ev, "unknown event type %q", ev.Type)
		}
	}
	return r, nil
}

// canRecord reports whether stages may journal outputs and resources in s.
// Reconciliation on resume can record before the run re-enters a phase.
func canRecord(s State) bool { return s.IsActive() || s.IsResumable() }

// Started reports whether any stage attempt has been journaled.
func (r *Run) Started() bool {
	for _, s := range r.Stages {
		if s.Attempts > 0 {
			return true
		}
	}
	return false
}

func upsertResource(list []ResourceRef, ref ResourceRef) []ResourceRef {
	for i, existing := range list {
		if existing.Kind == ref.Kind && existing.ExternalID == ref.ExternalID {
			ref.Created = ref.Created || existing.Created
			list[i] = ref
			return list
		}
	}
	return append(list, ref)
}
