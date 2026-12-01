package queue_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/queue"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

type recordHandler struct {
	got chan recordedWakeup
}

type recordedWakeup struct {
	w          ports.Wakeup
	timeBudget time.Duration
}

func (h *recordHandler) Handle(ctx context.Context, w ports.Wakeup) error {
	deadline, _ := ctx.Deadline()
	h.got <- recordedWakeup{w: w, timeBudget: time.Until(deadline)}
	return nil
}

func newQueue(t *testing.T, h queue.Handler) (*postgres.DB, *queue.Queue) {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.New(t)
	if err := queue.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate river: %v", err)
	}
	db := postgres.New(pool)
	q, err := queue.New(db, queue.Options{Handler: h})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	return db, q
}

func countJobs(t *testing.T, db *postgres.DB) int {
	t.Helper()
	var n int
	if err := db.Pool().QueryRow(context.Background(), `SELECT count(*) FROM river_job`).Scan(&n); err != nil {
		t.Fatalf("count river jobs: %v", err)
	}
	return n
}

func wakeupFixture() ports.Wakeup {
	var g ports.RandomIDs
	return ports.Wakeup{
		Kind:        ports.WakeNotify,
		WorkspaceID: ports.NewID[domain.WorkspaceID](g),
		OwnerID:     ports.NewID[domain.UserID](g),
		TargetID:    ports.NewID[domain.JobID](g).String(),
	}
}

func TestEnqueueRunsHandlerWithReferences(t *testing.T) {
	ctx := context.Background()
	h := &recordHandler{got: make(chan recordedWakeup, 1)}
	db, q := newQueue(t, h)
	if err := q.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = q.Stop(context.Background()) })

	for _, tc := range []struct {
		kind    ports.WakeupKind
		timeout time.Duration
	}{
		{ports.WakeNotify, river.JobTimeoutDefault},
		{ports.WakeJobAdvance, queue.DefaultAdvanceTimeout},
	} {
		want := wakeupFixture()
		want.Kind = tc.kind
		if err := db.WithTx(ctx, func(ctx context.Context) error {
			return q.Enqueue(ctx, want)
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		select {
		case got := <-h.got:
			if got.w != want {
				t.Fatalf("handler got %+v, want %+v", got.w, want)
			}
			if got.timeBudget <= tc.timeout-20*time.Second || got.timeBudget > tc.timeout {
				t.Fatalf("%s handler got deadline budget %s, want near %s", tc.kind, got.timeBudget, tc.timeout)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("handler was not called")
		}
	}
}

func TestEnqueueJoinsCallerTransaction(t *testing.T) {
	ctx := context.Background()
	db, q := newQueue(t, nil)

	errBoom := errors.New("boom")
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := q.Enqueue(ctx, wakeupFixture()); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("expected rollback error, got %v", err)
	}
	if n := countJobs(t, db); n != 0 {
		t.Fatalf("rolled-back enqueue left %d jobs", n)
	}
}

func TestEnqueueUniqueKeyDeduplicatesPendingWakeupsByKeyAlone(t *testing.T) {
	ctx := context.Background()
	db, q := newQueue(t, nil)

	w := wakeupFixture()
	w.UniqueKey = "job-advance-1"
	w.RunAt = time.Now().Add(time.Hour)
	other := w
	other.Kind = ports.WakeJobAdvance
	other.OwnerID = domain.UserID{}
	if err := q.Enqueue(ctx, w, w, other); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if n := countJobs(t, db); n != 1 {
		t.Fatalf("unique wake-ups inserted %d jobs, want 1", n)
	}
	if err := q.Enqueue(ctx, other); err != nil {
		t.Fatalf("enqueue again: %v", err)
	}
	if n := countJobs(t, db); n != 1 {
		t.Fatalf("pending key inserted a duplicate: %d jobs, want 1", n)
	}
}

func TestEnqueueUniqueKeyAllowsFollowUpAfterCompletion(t *testing.T) {
	ctx := context.Background()
	h := &recordHandler{got: make(chan recordedWakeup, 4)}
	db, q := newQueue(t, h)
	if err := q.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = q.Stop(context.Background()) })

	w := wakeupFixture()
	w.UniqueKey = "notify-1"
	if err := q.Enqueue(ctx, w); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	<-h.got
	waitForState(t, db, "completed", 1)

	if err := q.Enqueue(ctx, w); err != nil {
		t.Fatalf("follow-up enqueue: %v", err)
	}
	<-h.got
	waitForState(t, db, "completed", 2)
}

func TestEnqueueRejectsChatTurnMissingIDs(t *testing.T) {
	ctx := context.Background()
	db, q := newQueue(t, nil)

	w := wakeupFixture()
	w.Kind = ports.WakeChatTurn
	w.OwnerID = domain.UserID{}
	if err := q.Enqueue(ctx, w); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("chat turn without owner: err = %v, want invalid", err)
	}
	if n := countJobs(t, db); n != 0 {
		t.Fatalf("invalid chat turn inserted %d jobs", n)
	}
}

func TestStartIgnoresCallerCancellation(t *testing.T) {
	h := &recordHandler{got: make(chan recordedWakeup, 1)}
	db, q := newQueue(t, h)
	startCtx, cancel := context.WithCancel(context.Background())
	if err := q.Start(startCtx); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = q.Stop(context.Background()) })
	cancel()

	if err := q.Enqueue(context.Background(), wakeupFixture()); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	select {
	case <-h.got:
	case <-time.After(20 * time.Second):
		t.Fatalf("queue stopped after start context was cancelled (jobs in table: %d)", countJobs(t, db))
	}
}

func waitForState(t *testing.T, db *postgres.DB, state string, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := db.Pool().QueryRow(context.Background(),
			`SELECT count(*) FROM river_job WHERE state = $1::river_job_state`, state).Scan(&n); err != nil {
			t.Fatalf("count %s jobs: %v", state, err)
		}
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s jobs = %d, want %d", state, n, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestEnqueueRejectsUnknownKind(t *testing.T) {
	_, q := newQueue(t, nil)
	w := wakeupFixture()
	w.Kind = ports.WakeupKind("bogus")
	if err := q.Enqueue(context.Background(), w); err == nil {
		t.Fatal("expected error for unknown wake-up kind")
	}
}

func TestStartWithoutHandlerFails(t *testing.T) {
	_, q := newQueue(t, nil)
	if err := q.Start(context.Background()); err == nil {
		t.Fatal("expected error starting a queue without a handler")
	}
}
