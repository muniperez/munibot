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
}

// MemoryJournal is an in-memory [Journal] for tests.
type MemoryJournal struct {
	mu   sync.Mutex
	runs map[string][]Event
}

// NewMemoryJournal returns an empty in-memory journal.
func NewMemoryJournal() *MemoryJournal {
	return &MemoryJournal{runs: map[string][]Event{}}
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

// Replay reconstructs a run from its events.
func Replay(events []Event) (*Run, error) {
	if len(events) == 0 {
		return nil, ErrRunNotFound
	}
	if events[0].Type != EventPlanned || events[0].Plan == nil {
		return nil, fmt.Errorf("%w: journal for %s does not start with a plan", ErrInvalidPlan, events[0].RunID)
	}
	r := &Run{ID: events[0].RunID, State: StateDraft, Outputs: map[string]string{}}
	for _, ev := range events {
		r.UpdatedAt = ev.Time
		switch ev.Type {
		case EventPlanned:
			r.Plan, r.Digest, r.State = ev.Plan, ev.Digest, StatePlanned
			r.Stages = r.Stages[:0]
			for _, s := range ev.Plan.Stages {
				r.Stages = append(r.Stages, StageRecord{Name: s.Name, Phase: s.Phase, Status: StagePending})
			}
		case EventApproved:
			r.Approval = &Approval{Digest: ev.Digest, Actor: ev.Actor, At: ev.Time}
			r.State = StateApproved
		case EventStateChanged:
			r.State = ev.State
			if ev.Error != "" {
				r.LastError = ev.Error
			}
		case EventStageStarted, EventStageSucceeded, EventStageFailed, EventStageNeedsOp:
			s := r.Stage(ev.Stage)
			if s == nil {
				return nil, fmt.Errorf("%w: event for unknown stage %q", ErrInvalidPlan, ev.Stage)
			}
			s.UpdatedAt = ev.Time
			switch ev.Type {
			case EventStageStarted:
				s.Status, s.Attempts = StageStarted, max(s.Attempts, ev.Attempt)
			case EventStageSucceeded:
				s.Status, s.Reconciled, s.LastError = StageSucceeded, ev.Reconciled, ""
			case EventStageFailed:
				s.Status, s.LastError = StageFailed, ev.Error
			case EventStageNeedsOp:
				s.Status, s.LastError = StageNeedsOperator, ev.Error
			}
		case EventOutputRecorded:
			r.Outputs[ev.Key] = ev.Value
		case EventResourceRecorded:
			if ev.Resource != nil {
				r.Resources = upsertResource(r.Resources, *ev.Resource)
			}
		}
	}
	return r, nil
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
