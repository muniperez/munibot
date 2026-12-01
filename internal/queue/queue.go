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
	// Logger receives River's logs. Nil uses slog.Default.
	Logger *slog.Logger
}

// Queue enqueues wake-ups and, when started with a Handler, runs them.
type Queue struct {
	db     *postgres.DB
	client *river.Client[pgx.Tx]
	hasWrk bool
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
	cfg := &river.Config{
		MaxAttempts: maxAttempts,
		Logger:      opts.Logger,
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	q := &Queue{db: db, hasWrk: opts.Handler != nil}
	if opts.Handler != nil {
		workers := river.NewWorkers()
		river.AddWorker(workers, &wakeupWorker[advanceArgs]{handler: opts.Handler})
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

// Enqueue implements [ports.Queue]. Called inside [postgres.DB.WithTx], the
// jobs are inserted in that transaction and commit or roll back with it.
func (q *Queue) Enqueue(ctx context.Context, ws ...ports.Wakeup) error {
	if len(ws) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, 0, len(ws))
	// River's batch insert cannot upsert the same unique job twice in one
	// statement, so keep the first wake-up for each unique key.
	seen := make(map[uniqueKey]bool, len(ws))
	for _, w := range ws {
		if w.UniqueKey != "" {
			k := uniqueKey{w.Kind, w.WorkspaceID, w.OwnerID, w.TargetID, w.UniqueKey}
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		p, err := insertParams(w)
		if err != nil {
			return err
		}
		params = append(params, p)
	}
	if tx, ok := q.db.Querier(ctx).(pgx.Tx); ok {
		if _, err := q.client.InsertManyTx(ctx, tx, params); err != nil {
			return fmt.Errorf("enqueue wake-ups: %w", err)
		}
		return nil
	}
	if _, err := q.client.InsertMany(ctx, params); err != nil {
		return fmt.Errorf("enqueue wake-ups: %w", err)
	}
	return nil
}

// uniqueKey identifies wake-ups that River deduplicates while pending.
type uniqueKey struct {
	kind      ports.WakeupKind
	workspace domain.WorkspaceID
	owner     domain.UserID
	target    string
	key       string
}

// insertParams converts a wake-up into River insert parameters. A non-empty
// UniqueKey deduplicates pending jobs with identical args; RunAt delays
// delivery.
func insertParams(w ports.Wakeup) (river.InsertManyParams, error) {
	args, err := newArgs(w)
	if err != nil {
		return river.InsertManyParams{}, err
	}
	opts := &river.InsertOpts{}
	if !w.RunAt.IsZero() {
		opts.ScheduledAt = w.RunAt
	}
	if w.UniqueKey != "" {
		opts.UniqueOpts = river.UniqueOpts{ByArgs: true}
	}
	return river.InsertManyParams{Args: args, InsertOpts: opts}, nil
}

// Start begins processing wake-ups. It fails if the Queue was built without a
// Handler.
func (q *Queue) Start(ctx context.Context) error {
	if !q.hasWrk {
		return errors.New("start queue: no handler configured")
	}
	if err := q.client.Start(ctx); err != nil {
		return fmt.Errorf("start river: %w", err)
	}
	return nil
}

// Stop waits for in-flight wake-ups to finish, up to ctx's deadline.
func (q *Queue) Stop(ctx context.Context) error {
	if err := q.client.Stop(ctx); err != nil {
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
