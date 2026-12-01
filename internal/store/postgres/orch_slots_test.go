package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

func TestCapacitySlotScanAndRollback(t *testing.T) {
	ctx := t.Context()
	db := postgres.New(pgtest.New(t))
	capacity := postgres.NewCapacityStore(db)
	limits := ports.SlotLimits{Global: 2, Workspace: 1, Provider: 2, Account: 2}
	request := func() ports.SlotRequest {
		return ports.SlotRequest{Pool: ports.PoolChat, WorkspaceID: newID[domain.WorkspaceID](),
			Provider: "fake", AccountRef: "account-ref", Holder: newID[domain.RunID]()}
	}
	reserve := func(ctx context.Context, req ports.SlotRequest, want bool) {
		t.Helper()
		if got, err := capacity.ReserveSlot(ctx, req, limits); err != nil || got != want {
			t.Fatalf("reserve = %v, %v; want %v", got, err, want)
		}
	}
	first, second := request(), request()
	insertRunErr := errors.New("run creation failed")
	if err := db.WithTx(ctx, func(tx context.Context) error {
		reserve(tx, first, true)
		page, err := capacity.ScanSlotHolders(ctx, domain.RunID{}, 2)
		if err != nil || len(page) != 0 {
			t.Fatalf("recovery saw an uncommitted reservation: %+v %v", page, err)
		}
		return insertRunErr
	}); !errors.Is(err, insertRunErr) {
		t.Fatalf("transaction = %v, want rollback", err)
	}
	if page, err := capacity.ScanSlotHolders(ctx, domain.RunID{}, 2); err != nil || len(page) != 0 {
		t.Fatalf("recovery saw a rolled-back reservation: %+v %v", page, err)
	}
	reserve(ctx, first, true)
	reserve(ctx, second, true)
	reserve(ctx, first, true)
	reserve(ctx, request(), false)
	after := domain.RunID{}
	want := map[domain.RunID]domain.WorkspaceID{first.Holder: first.WorkspaceID, second.Holder: second.WorkspaceID}
	for range 2 {
		page, err := capacity.ScanSlotHolders(ctx, after, 1)
		if err != nil || len(page) != 1 {
			t.Fatalf("scan after %s: %+v %v", after, page, err)
		}
		slot := page[0]
		workspace, found := want[slot.Holder]
		if !found || slot.Pool != ports.PoolChat || slot.WorkspaceID != workspace || slot.ReservedAt.IsZero() {
			t.Fatalf("invalid slot: %+v", slot)
		}
		after = slot.Holder
		delete(want, slot.Holder)
	}
	for _, holder := range []domain.RunID{first.Holder, second.Holder} {
		if err := capacity.ReleaseSlot(ctx, holder); err != nil {
			t.Fatal(err)
		}
	}
	if page, err := capacity.ScanSlotHolders(ctx, domain.RunID{}, 2); err != nil || len(page) != 0 {
		t.Fatalf("released slots still visible: %+v %v", page, err)
	}
}
