package queue

import (
	"context"
	"fmt"
	"time"

	"github.com/riverqueue/river"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// wakeupArgs is the payload of every River job. It carries references only;
// handlers reload the current record and treat stale or duplicate wake-ups
// as no-ops.
type wakeupArgs struct {
	WorkspaceID string `json:"workspace_id"`
	OwnerID     string `json:"owner_id,omitempty"`
	TargetID    string `json:"target_id"`
	// UniqueKey is matched against pending jobs by Enqueue.
	UniqueKey string `json:"unique_key,omitempty"`
}

// kindTag names the wake-up kind carried by a River job kind.
type kindTag interface {
	wakeupKind() ports.WakeupKind
}

// kindArgs is the River job args type for the wake-up kind K. Its River job
// kind is the wake-up kind, and it routes to the queue for that kind.
type kindArgs[K kindTag] struct {
	wakeupArgs
}

// Kind returns the River job kind, which equals the wake-up kind.
func (kindArgs[K]) Kind() string {
	var k K
	return string(k.wakeupKind())
}

// InsertOpts routes the job to the queue for its wake-up kind.
func (kindArgs[K]) InsertOpts() river.InsertOpts {
	var k K
	return river.InsertOpts{Queue: queueName(k.wakeupKind())}
}

// wakeup converts the job args back into a wake-up for the handler.
func (a kindArgs[K]) wakeup() (ports.Wakeup, error) {
	var k K
	w, err := a.toWakeup(k.wakeupKind())
	if err != nil {
		return ports.Wakeup{}, err
	}
	return w, validate(w)
}

func (a wakeupArgs) toWakeup(kind ports.WakeupKind) (ports.Wakeup, error) {
	ws, err := domain.ParseID[domain.WorkspaceID](a.WorkspaceID)
	if err != nil {
		return ports.Wakeup{}, fmt.Errorf("wake-up workspace: %w", err)
	}
	w := ports.Wakeup{
		Kind:        kind,
		WorkspaceID: ws,
		TargetID:    a.TargetID,
		UniqueKey:   a.UniqueKey,
	}
	if a.OwnerID != "" {
		owner, err := domain.ParseID[domain.UserID](a.OwnerID)
		if err != nil {
			return ports.Wakeup{}, fmt.Errorf("wake-up owner: %w", err)
		}
		w.OwnerID = owner
	}
	return w, nil
}

type advanceTag struct{}

func (advanceTag) wakeupKind() ports.WakeupKind { return ports.WakeJobAdvance }

type gateExpireTag struct{}

func (gateExpireTag) wakeupKind() ports.WakeupKind { return ports.WakeGateExpire }

type deliveryReconcileTag struct{}

func (deliveryReconcileTag) wakeupKind() ports.WakeupKind { return ports.WakeDeliveryReconcile }

type notifyTag struct{}

func (notifyTag) wakeupKind() ports.WakeupKind { return ports.WakeNotify }

type chatTurnTag struct{}

func (chatTurnTag) wakeupKind() ports.WakeupKind { return ports.WakeChatTurn }

// One River job args type per wake-up kind.
type (
	advanceArgs           = kindArgs[advanceTag]
	gateExpireArgs        = kindArgs[gateExpireTag]
	deliveryReconcileArgs = kindArgs[deliveryReconcileTag]
	notifyArgs            = kindArgs[notifyTag]
	chatTurnArgs          = kindArgs[chatTurnTag]
)

// allKinds lists every wake-up kind.
var allKinds = []ports.WakeupKind{
	ports.WakeJobAdvance,
	ports.WakeGateExpire,
	ports.WakeDeliveryReconcile,
	ports.WakeNotify,
	ports.WakeChatTurn,
}

// validate rejects wake-ups that cannot be delivered safely. A chat turn's
// target is readable only within its owner, so it must name all three.
func validate(w ports.Wakeup) error {
	if w.Kind == ports.WakeChatTurn && (w.WorkspaceID.IsZero() || w.OwnerID.IsZero() || w.TargetID == "") {
		return domain.Permanent(domain.KindInvalid, "chat_turn_ids_missing",
			"chat turn wake-up requires workspace, owner, and target", nil)
	}
	return nil
}

// newArgs builds the River job args for a wake-up.
func newArgs(w ports.Wakeup) (river.JobArgs, error) {
	base := wakeupArgs{
		WorkspaceID: w.WorkspaceID.String(),
		OwnerID:     w.OwnerID.String(),
		TargetID:    w.TargetID,
		UniqueKey:   w.UniqueKey,
	}
	switch w.Kind {
	case ports.WakeJobAdvance:
		return advanceArgs{base}, nil
	case ports.WakeGateExpire:
		return gateExpireArgs{base}, nil
	case ports.WakeDeliveryReconcile:
		return deliveryReconcileArgs{base}, nil
	case ports.WakeNotify:
		return notifyArgs{base}, nil
	case ports.WakeChatTurn:
		return chatTurnArgs{base}, nil
	}
	return nil, fmt.Errorf("enqueue wake-up: unknown kind %q", w.Kind)
}

// wakeupJob is a River job args type that converts back to a wake-up.
type wakeupJob interface {
	river.JobArgs
	wakeup() (ports.Wakeup, error)
}

// wakeupWorker runs a [Handler] for one wake-up kind.
type wakeupWorker[T wakeupJob] struct {
	river.WorkerDefaults[T]
	handler Handler
	timeout time.Duration
}

func (w *wakeupWorker[T]) Timeout(*river.Job[T]) time.Duration { return w.timeout }

// Work hands the wake-up to the handler. Permanent failures and malformed
// wake-ups are cancelled instead of retried; other errors are retried.
func (w *wakeupWorker[T]) Work(ctx context.Context, job *river.Job[T]) error {
	wk, err := job.Args.wakeup()
	if err != nil {
		return river.JobCancel(err)
	}
	return classify(w.handler.Handle(ctx, wk))
}
