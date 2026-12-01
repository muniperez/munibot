package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
)

func TestReceiptTransactionVisibility(t *testing.T) {
	e := newWorkEnv(t)
	store := postgres.NewStore(e.db)
	repo := store.Receipts()
	e.must(store.Users().CreateUser(e.ctx, domain.User{ID: e.own.OwnerID}))
	other := genID[domain.WorkspaceID]()
	for _, ws := range []domain.WorkspaceID{e.own.WorkspaceID, other} {
		e.must(store.Workspaces().CreateWorkspace(e.ctx, domain.Workspace{ID: ws, Name: "w", CreatedByUserID: e.own.OwnerID}))
	}

	type insertResult struct {
		r       domain.Receipt
		created bool
	}
	abort := errors.New("abort receipt")
	for _, outcome := range []string{"commit", "rollback"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
			original := domain.Receipt{
				ID: genID[domain.ReceiptID](), WorkspaceID: e.own.WorkspaceID,
				Source: domain.SourceRef{Source: domain.SourceGitHub, Key: outcome, EventID: "123", URL: "https://example.test/event"},
				Action: "job.cancel", Outcome: domain.ReceiptApplied, Code: "snapshot", ActorUserID: e.own.OwnerID,
				TargetType: "job", TargetID: "job-1", JobEventSeq: 17, CreatedAt: e.now,
			}
			replay := original
			replay.ID, replay.ActorUserID, replay.Code = genID[domain.ReceiptID](), domain.UserID{}, "different"
			inserted, started := make(chan int32, 1), make(chan int32, 1)
			release := make(chan struct{})
			firstDone, replayDone := make(chan error, 1), make(chan error, 1)
			var writers sync.WaitGroup
			defer func() {
				cancel()
				writers.Wait()
			}()
			var result insertResult
			writers.Go(func() {
				firstDone <- store.InTx(ctx, func(tx context.Context) error {
					var pid int32
					if err := e.db.Querier(tx).QueryRow(tx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
						return err
					}
					r, created, err := repo.RecordReceipt(tx, original)
					if err != nil || !created || r != original {
						return fmt.Errorf("first insert = %+v, %v, %v", r, created, err)
					}
					inserted <- pid
					select {
					case <-release:
						if outcome == "rollback" {
							return abort
						}
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			})
			var writerPID int32
			select {
			case writerPID = <-inserted:
			case err := <-firstDone:
				t.Fatalf("first insert failed: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if _, err := repo.ReceiptBySource(ctx, original.WorkspaceID, original.Source.Source, original.Source.Key); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("uncommitted receipt visible to lookup: %v", err)
			}

			// A lock observation (rather than a sleep) proves the replay
			// attempted the write before the first transaction was released.
			writers.Go(func() {
				replayDone <- store.InTx(ctx, func(tx context.Context) error {
					var pid int32
					if err := e.db.Querier(tx).QueryRow(tx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
						return err
					}
					started <- pid
					var err error
					result.r, result.created, err = repo.RecordReceipt(tx, replay)
					return err
				})
			})
			var replayPID int32
			select {
			case replayPID = <-started:
			case err := <-replayDone:
				t.Fatalf("replay transaction failed: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			for {
				var blocked bool
				err := e.pool.QueryRow(ctx, `SELECT $1::integer = ANY(pg_blocking_pids($2::integer))`, writerPID, replayPID).Scan(&blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-replayDone:
					t.Fatalf("same-key replay returned before first transaction finished: %v", err)
				case <-time.After(10 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			close(release)
			initialErr := <-firstDone
			if err := <-replayDone; err != nil {
				t.Fatal(err)
			}
			want := original
			if outcome == "rollback" {
				want = replay
				if !errors.Is(initialErr, abort) {
					t.Fatalf("writer did not roll back: %v", initialErr)
				}
			} else if initialErr != nil {
				t.Fatal(initialErr)
			}
			if result.r != want || result.created != (outcome == "rollback") {
				t.Fatalf("replay result = %+v; want %+v (%s)", result, want, outcome)
			}
			fresh := postgres.NewReceiptStore(postgres.New(e.pool))
			got, err := fresh.ReceiptBySource(ctx, want.WorkspaceID, want.Source.Source, want.Source.Key)
			if err != nil || got != want {
				t.Fatalf("persisted receipt = %+v, %v; want %+v", got, err, want)
			}
			if _, err := fresh.ReceiptBySource(ctx, other, want.Source.Source, want.Source.Key); !errors.Is(err, domain.ErrNotFound) {
				t.Fatalf("receipt visible in another workspace: %v", err)
			}
			separate := want
			separate.WorkspaceID, separate.ID = other, genID[domain.ReceiptID]()
			if got, created, err := fresh.RecordReceipt(ctx, separate); err != nil || !created || got != separate {
				t.Fatalf("same key in another workspace = %+v, %v, %v", got, created, err)
			}
		})
	}
}
