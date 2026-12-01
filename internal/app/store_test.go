package app

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

func TestPGScannerQueriesSchema(t *testing.T) {
	store := newPGStore(postgres.New(pgtest.New(t)))
	ctx := context.Background()
	sc := store.Recovery()
	if jobs, err := sc.ScanNonterminalJobs(ctx, domain.JobID{}, 10); err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, %v", jobs, err)
	}
	if runs, err := sc.ScanActiveRuns(ctx, domain.RunID{}, 10); err != nil || len(runs) != 0 {
		t.Errorf("runs = %v, %v", runs, err)
	}
	if ds, err := sc.ScanUnconfirmedDeliveries(ctx, domain.DeliveryID{}, 10); err != nil || len(ds) != 0 {
		t.Errorf("deliveries = %v, %v", ds, err)
	}
	if hs, err := store.Slots().ScanSlotHolders(ctx, domain.RunID{}, 10); err != nil || len(hs) != 0 {
		t.Errorf("slot holders = %v, %v", hs, err)
	}
}

func TestReceiptsRollBackWithTransaction(t *testing.T) {
	r := newMemReceipts()
	ctx := context.Background()
	rec := domain.Receipt{
		ID: domain.IDFromUUID[domain.ReceiptID](uuid.New()), WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		Source: domain.SourceRef{Source: domain.SourceGitHub, Key: "k1"}, Action: "job.cancel", Outcome: domain.ReceiptApplied,
	}
	abort := errors.New("abort")
	err := withUndo(ctx, func(ctx context.Context) error {
		if _, created, err := r.RecordReceipt(ctx, rec); err != nil || !created {
			t.Fatalf("record = %v, %v", created, err)
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("withUndo = %v", err)
	}
	if _, err := r.ReceiptBySource(ctx, rec.WorkspaceID, rec.Source.Source, rec.Source.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("receipt survived rollback: %v", err)
	}
	if err := withUndo(ctx, func(ctx context.Context) error { _, _, err := r.RecordReceipt(ctx, rec); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReceiptBySource(ctx, rec.WorkspaceID, rec.Source.Source, rec.Source.Key); err != nil {
		t.Errorf("committed receipt missing: %v", err)
	}
}
