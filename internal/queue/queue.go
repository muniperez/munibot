// Package queue implements [ports.Queue] on River, backed by the same
// PostgreSQL database as the store. Each [ports.WakeupKind] is one River job
// kind with its own queue, so concurrency is configured per kind. Jobs carry
// references only; handlers reload current state.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/store/postgres"
)

// DefaultConcurrency is the worker count per wake-up kind when Options does
// not set one.
const DefaultConcurrency = 4

// DefaultMaxAttempts bounds retries of a wake-up before River discards it.
// Handlers reload state, so a discarded wake-up is recovered by the
// orchestrator's periodic scan rather than lost.
const DefaultMaxAttempts = 10

// DefaultAdvanceTimeout bounds a job.advance attempt while allowing long
// planning, dispatch, and validation stages.
const DefaultAdvanceTimeout = 6 * time.Hour

// DefaultShutdownTimeout is how long Stop waits for in-flight handlers before
// cancelling them.
const DefaultShutdownTimeout = 30 * time.Second

// stopGrace is extra time Stop allows past the shutdown timeout for River to
// finish cancelling handlers.
const stopGrace = 5 * time.Second

// Handler processes one wake-up. It must reload the referenced record and
// treat stale or duplicate wake-ups as no-ops. Errors marked non-retryable
// with [domain.Permanent] are not retried; other errors are retried with
// River's backoff.
type Handler interface {
	Handle(ctx context.Context, w ports.Wakeup) error
}

// Options configures a [Queue].
type Options struct {
	// Handler runs wake-ups. A Queue without a Handler can enqueue but not
	// start workers.
	Handler Handler
	// Concurrency maps a wake-up kind to its worker count. Missing kinds use
	// [DefaultConcurrency].
	Concurrency map[ports.WakeupKind]int
	// MaxAttempts is the River attempt limit per job. Zero uses
	// [DefaultMaxAttempts].
	MaxAttempts int
	// AdvanceTimeout bounds only job.advance. Set it above the longest
	// configured stage, including dispatch waves and validation checks.
	// Zero uses [DefaultAdvanceTimeout].
	AdvanceTimeout time.Duration
	// ShutdownTimeout is how long Stop waits for running handlers before
	// cancelling their contexts. Zero uses [DefaultShutdownTimeout].
	ShutdownTimeout time.Duration
	// Logger receives River's logs. Nil uses slog.Default.
	Logger *slog.Logger
}

// Queue enqueues wake-ups and, when started with a Handler, runs them.
type Queue struct {
	db     *postgres.DB
	client *river.Client[pgx.Tx]
	hasWrk bool
	// shutdownTimeout bounds Stop before River cancels running handlers.
	shutdownTimeout time.Duration
}

var _ ports.Queue = (*Queue)(nil)

// Migrate applies River's schema migrations. It is idempotent and independent
// of the goose migrations in the store.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("create river migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("apply river migrations: %w", err)
	}
	return nil
}

// New builds a Queue on db. It does not start workers; call Start for that.
func New(db *postgres.DB, opts Options) (*Queue, error) {
	if db == nil {
		return nil, errors.New("new queue: nil database")
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = DefaultMaxAttempts
	}
	advanceTimeout := opts.AdvanceTimeout
	if advanceTimeout < 0 {
		return nil, errors.New("new queue: advance timeout cannot be negative")
	}
	if advanceTimeout == 0 {
		advanceTimeout = DefaultAdvanceTimeout
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	cfg := &river.Config{
		MaxAttempts:     maxAttempts,
		Logger:          opts.Logger,
		SoftStopTimeout: shutdownTimeout,
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	q := &Queue{db: db, hasWrk: opts.Handler != nil, shutdownTimeout: shutdownTimeout}
	if opts.Handler != nil {
		workers := river.NewWorkers()
		river.AddWorker(workers, &wakeupWorker[advanceArgs]{handler: opts.Handler, timeout: advanceTimeout})
		river.AddWorker(workers, &wakeupWorker[gateExpireArgs]{handler: opts.Handler})
		river.AddWorker(workers, &wakeupWorker[deliveryReconcileArgs]{handler: opts.Handler})
		river.AddWorker(workers, &wakeupWorker[notifyArgs]{handler: opts.Handler})
		river.AddWorker(workers, &wakeupWorker[chatTurnArgs]{handler: opts.Handler})
		cfg.Workers = workers
		cfg.Queues = make(map[string]river.QueueConfig, len(allKinds))
		for _, kind := range allKinds {
			n := opts.Concurrency[kind]
			if n <= 0 {
				n = DefaultConcurrency
			}
			cfg.Queues[queueName(kind)] = river.QueueConfig{MaxWorkers: n}
		}
	}
	client, err := river.NewClient(riverpgxv5.New(db.Pool()), cfg)
	if err != nil {
		return nil, fmt.Errorf("create river client: %w", err)
	}
	q.client = client
	return q, nil
}

// Enqueue implements [ports.Queue]. The jobs are inserted in one transaction:
// the caller's if one is ambient, otherwise a new one. A non-empty UniqueKey
// is skipped when a pending job with that key exists. Running and completed
// jobs do not block a follow-up.
func (q *Queue) Enqueue(ctx context.Context, ws ...ports.Wakeup) error {
	if len(ws) == 0 {
		return nil
	}
	return q.db.WithTx(ctx, func(ctx context.Context) error {
		tx, ok := q.db.Querier(ctx).(pgx.Tx)
		if !ok {
			return errors.New("enqueue wake-ups: no transaction")
		}
		params := make([]river.InsertManyParams, 0, len(ws))
		seen := make(map[string]bool, len(ws))
		for _, w := range ws {
			p, err := insertParams(w)
			if err != nil {
				return err
			}
			if w.UniqueKey != "" {
				if seen[w.UniqueKey] {
					continue
				}
				seen[w.UniqueKey] = true
				pending, err := hasPendingKey(ctx, tx, w.UniqueKey)
				if err != nil {
					return err
				}
				if pending {
					continue
				}
			}
			params = append(params, p)
		}
		if len(params) == 0 {
			return nil
		}
		if _, err := q.client.InsertManyTx(ctx, tx, params); err != nil {
			return fmt.Errorf("enqueue wake-ups: %w", err)
		}
		return nil
	})
}

// hasPendingKey reports whether a pending job carries key. It takes a
// transaction-scoped advisory lock on the key so concurrent enqueues of the
// same key serialize and cannot both insert.
func hasPendingKey(ctx context.Context, tx pgx.Tx, key string) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, uniqueLockPrefix+key); err != nil {
		return false, fmt.Errorf("lock wake-up key: %w", err)
	}
	var pending bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM river_job
			WHERE args->>'unique_key' = $1
			  AND state IN ('available', 'pending', 'retryable', 'scheduled'))`, key).Scan(&pending); err != nil {
		return false, fmt.Errorf("check pending wake-up key: %w", err)
	}
	return pending, nil
}

// uniqueLockPrefix namespaces advisory lock keys for wake-up unique keys.
const uniqueLockPrefix = "munibot:wakeup-unique:"

// insertParams converts a wake-up into River insert parameters. RunAt delays
// delivery.
func insertParams(w ports.Wakeup) (river.InsertManyParams, error) {
	if err := validate(w); err != nil {
		return river.InsertManyParams{}, err
	}
	args, err := newArgs(w)
	if err != nil {
		return river.InsertManyParams{}, err
	}
	opts := &river.InsertOpts{}
	if !w.RunAt.IsZero() {
		opts.ScheduledAt = w.RunAt
	}
	return river.InsertManyParams{Args: args, InsertOpts: opts}, nil
}

// Start begins processing wake-ups. It fails if the Queue was built without a
// Handler. Cancelling ctx does not stop the queue; call Stop instead, so an
// early caller cancellation cannot interrupt running handlers.
func (q *Queue) Start(ctx context.Context) error {
	if !q.hasWrk {
		return errors.New("start queue: no handler configured")
	}
	if err := q.client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("start river: %w", err)
	}
	return nil
}

// Stop stops fetching and waits for running handlers. River cancels their
// contexts after the shutdown timeout. If ctx ends first, Stop cancels them
// immediately and returns the error.
func (q *Queue) Stop(ctx context.Context) error {
	stopCtx, cancel := context.WithTimeout(ctx, q.shutdownTimeout+stopGrace)
	defer cancel()
	if err := q.client.Stop(stopCtx); err != nil {
		hardCtx, hardCancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
		defer hardCancel()
		if hardErr := q.client.StopAndCancel(hardCtx); hardErr != nil {
			return fmt.Errorf("stop river: %w", errors.Join(err, hardErr))
		}
		return fmt.Errorf("stop river: %w", err)
	}
	return nil
}

// classify cancels permanent handler failures so they are not retried.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var de *domain.Error
	if errors.As(err, &de) && !de.Retryable {
		return river.JobCancel(err)
	}
	return err
}

// queueName is the River queue for a wake-up kind. Dots are replaced because
// River queue names are identifiers.
func queueName(kind ports.WakeupKind) string {
	return strings.ReplaceAll(string(kind), ".", "_")
}
