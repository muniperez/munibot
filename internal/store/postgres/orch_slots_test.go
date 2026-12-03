package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/hosts"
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

func TestLaunchIntentStore(t *testing.T) {
	ctx := t.Context()
	store := postgres.NewLaunchIntentStore(postgres.New(pgtest.New(t)))
	ws, job := newID[domain.WorkspaceID](), newID[domain.JobID]()
	mk := func(run domain.RunID) hosts.LaunchIntent {
		return hosts.LaunchIntent{ID: uuid.New(), CreatedAt: time.Now().UTC(),
			Owner: ports.ResourceOwner{WorkspaceID: ws, JobID: job, RunID: run}}
	}
	withRun, jobOnly := mk(newID[domain.RunID]()), mk(domain.RunID{})
	for _, in := range []hosts.LaunchIntent{withRun, jobOnly, mk(domain.RunID{})} {
		if err := store.RecordLaunch(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordLaunch(ctx, withRun); err != nil {
		t.Fatalf("re-recording must be idempotent: %v", err)
	}
	got, err := store.ListLaunches(ctx, ws, job)
	if err != nil || len(got) != 3 {
		t.Fatalf("list = %+v, %v", got, err)
	}
	if other, _ := store.ListLaunches(ctx, ws, newID[domain.JobID]()); len(other) != 0 {
		t.Fatalf("other job saw intents: %+v", other)
	}
	for _, in := range []hosts.LaunchIntent{withRun, jobOnly} {
		if err := store.SettleLaunch(ctx, ws, in.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SettleLaunch(ctx, ws, withRun.ID); err != nil {
		t.Fatalf("settle must be idempotent: %v", err)
	}
	got, err = store.ListLaunches(ctx, ws, job)
	if err != nil || len(got) != 1 || !got[0].Owner.RunID.IsZero() {
		t.Fatalf("after settle = %+v, %v", got, err)
	}

	chatRun := newID[domain.RunID]()
	chat := hosts.LaunchIntent{ID: uuid.New(), CreatedAt: time.Now().UTC(),
		Owner: ports.ResourceOwner{WorkspaceID: ws, RunID: chatRun}}
	if err := store.RecordLaunch(ctx, chat); err != nil {
		t.Fatalf("jobless chat intent: %v", err)
	}
	if got, err := store.ListChatLaunches(ctx, ws, chatRun); err != nil || len(got) != 1 || got[0].Owner != chat.Owner {
		t.Fatalf("chat list = %+v, %v", got, err)
	}
	if got, _ := store.ListLaunches(ctx, ws, job); len(got) != 1 {
		t.Fatalf("chat intent leaked into a job listing: %+v", got)
	}
	if other, _ := store.ListChatLaunches(ctx, ws, newID[domain.RunID]()); len(other) != 0 {
		t.Fatalf("other chat run saw intents: %+v", other)
	}
	ownerless := hosts.LaunchIntent{ID: uuid.New(), CreatedAt: time.Now().UTC(), Owner: ports.ResourceOwner{WorkspaceID: ws}}
	if err := store.RecordLaunch(ctx, ownerless); err == nil {
		t.Fatal("intent without job or run accepted")
	}
	if err := store.SettleLaunch(ctx, ws, chat.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.ListChatLaunches(ctx, ws, chatRun); len(got) != 0 {
		t.Fatalf("chat intent not settled: %+v", got)
	}
}
