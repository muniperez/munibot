package postgres_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
)

func TestRecoveryScans(t *testing.T) {
	e := newWorkEnv(t)
	store := postgres.NewStore(e.db)
	scanner := store.Recovery()
	var wantWorkspaces []domain.WorkspaceID
	for i := 3; i >= 1; i-- {
		// Reverse insertion order; ID 2 is terminal and must be skipped.
		id := uuid.UUID{15: byte(i)}
		e.own.WorkspaceID = genID[domain.WorkspaceID]()
		p := e.project(100)
		r := e.request(p, "scan", 0)
		j, err := domain.NewJob(domain.IDFromUUID[domain.JobID](id), r,
			domain.Actor{UserID: e.own.OwnerID, WorkspaceID: e.own.WorkspaceID}, p, e.now)
		e.must(err)
		e.must(store.Jobs().CreateJob(e.ctx, j))
		runState, deliveryState := domain.RunStarting, domain.DeliveryPending
		switch i {
		case 3:
			runState, deliveryState = domain.RunRunning, domain.DeliveryUncertain
		case 2:
			_, err := e.pool.Exec(e.ctx, `UPDATE jobs SET state = 'cancelled' WHERE workspace_id = $1 AND id = $2`, j.WorkspaceID, j.ID)
			e.must(err)
			runState, deliveryState = domain.RunCancelled, domain.DeliveryConfirmed
		}
		e.must(store.Runs().CreateRun(e.ctx, domain.Run{
			ID: domain.IDFromUUID[domain.RunID](id), Ownership: e.own, JobID: j.ID,
			Kind: domain.RunWorker, Status: runState, SandboxID: fmt.Sprintf("sandbox-%d", i),
		}))
		_, _, err = store.Deliveries().CreateDelivery(e.ctx, domain.Delivery{
			ID: domain.IDFromUUID[domain.DeliveryID](id), Ownership: e.own, JobID: j.ID, Effect: "test",
			Status: deliveryState, CreatedAt: e.now, UpdatedAt: e.now,
		})
		e.must(err)
		if i != 2 {
			wantWorkspaces = append(wantWorkspaces, e.own.WorkspaceID)
		}
	}

	var jobCursor domain.JobID
	var runCursor domain.RunID
	var deliveryCursor domain.DeliveryID
	for idx, wantID := range []uuid.UUID{{15: 1}, {15: 3}} {
		ws := wantWorkspaces[len(wantWorkspaces)-1-idx]
		jobs, err := scanner.ScanNonterminalJobs(e.ctx, jobCursor, 1)
		if err != nil || len(jobs) != 1 || jobs[0].ID.UUID() != wantID || jobs[0].WorkspaceID != ws {
			t.Fatalf("jobs page %d = %+v, %v", idx, jobs, err)
		}
		jobCursor = jobs[0].ID

		runs, err := scanner.ScanActiveRuns(e.ctx, runCursor, 1)
		if err != nil || len(runs) != 1 || runs[0].ID.UUID() != wantID || runs[0].WorkspaceID != ws {
			t.Fatalf("runs page %d = %+v, %v", idx, runs, err)
		}
		runCursor = runs[0].ID

		deliveries, err := scanner.ScanUnconfirmedDeliveries(e.ctx, deliveryCursor, 1)
		if err != nil || len(deliveries) != 1 || deliveries[0].ID.UUID() != wantID || deliveries[0].WorkspaceID != ws {
			t.Fatalf("deliveries page %d = %+v, %v", idx, deliveries, err)
		}
		deliveryCursor = deliveries[0].ID
	}
	e.must(store.InTx(e.ctx, func(tx context.Context) error {
		jobs, err := scanner.ScanNonterminalJobs(tx, jobCursor, 1)
		if len(jobs) != 0 {
			t.Errorf("jobs past last cursor = %+v", jobs)
		}
		return err
	}))
}
