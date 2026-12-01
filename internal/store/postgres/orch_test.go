package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

func newID[T domain.AnyID]() T { return domain.IDFromUUID[T](uuid.New()) }

func TestLeases(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	db := postgres.New(pool)
	repo := postgres.NewLeaseRepo(db)
	ws, owner := newID[domain.WorkspaceID](), newID[domain.UserID]()
	key := domain.LeaseKey{WorkspaceID: ws, Kind: "job", ID: "j1"}

	l1, err := repo.AcquireLease(ctx, key, owner, "a", time.Minute)
	if err != nil || l1.Token != 1 {
		t.Fatalf("acquire: %+v %v", l1, err)
	}
	if _, err := repo.AcquireLease(ctx, key, owner, "b", time.Minute); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("held lease acquired: %v", err)
	}
	if _, err := repo.RenewLease(ctx, key, l1.Token+1, time.Minute); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("wrong token renewed: %v", err)
	}
	if _, err := repo.RenewLease(ctx, key, l1.Token, time.Minute); err != nil {
		t.Fatal(err)
	}

	expire := func() {
		if _, err := pool.Exec(ctx, `UPDATE orch_leases SET expires_at = now() - interval '1 second'`); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	scanned, err := repo.ScanExpiredLeases(ctx, 10)
	if err != nil || len(scanned) != 1 || scanned[0].Holder != "a" {
		t.Fatalf("scan: %+v %v", scanned, err)
	}
	if _, err := repo.RenewLease(ctx, key, l1.Token, time.Minute); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expired lease renewed: %v", err)
	}
	l2, err := repo.AcquireLease(ctx, key, owner, "b", time.Minute)
	if err != nil || l2.Token <= l1.Token || l2.Holder != "b" {
		t.Fatalf("takeover: %+v %v", l2, err)
	}

	if err := repo.ReleaseLease(ctx, key, l1.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.RenewLease(ctx, key, l2.Token, time.Minute); err != nil {
		t.Fatalf("stale release affected holder: %v", err)
	}
	if err := repo.ReleaseLease(ctx, key, l2.Token); err != nil {
		t.Fatal(err)
	}
	if scanned, _ := repo.ScanExpiredLeases(ctx, 10); len(scanned) != 0 {
		t.Fatalf("released lease scanned: %+v", scanned)
	}
	l3, err := repo.AcquireLease(ctx, key, owner, "c", time.Minute)
	if err != nil || l3.Token <= l2.Token {
		t.Fatalf("reacquire: %+v %v", l3, err)
	}
}

func TestQuota(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewQuotaRepo(postgres.New(pgtest.New(t)))
	own := domain.Ownership{WorkspaceID: newID[domain.WorkspaceID](), OwnerID: newID[domain.UserID]()}
	job := newID[domain.JobID]()
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)

	q := domain.QuotaRecord{Ownership: own, Provider: "claude", AccountRef: "acct", Scope: "model-x",
		ResetAt: reset, LastObservedAt: reset, Source: "worker", AffectedJobs: []domain.JobID{job}}
	q.Version = 99
	if err := repo.PutQuotaRecord(ctx, q, 0); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutQuotaRecord(ctx, q, 0); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("duplicate create: %v", err)
	}
	got, err := repo.GetQuotaRecord(ctx, own.WorkspaceID, "claude", "acct", "model-x")
	if err != nil || got.Version != 1 || !got.ResetAt.Equal(reset) || len(got.AffectedJobs) != 1 || got.AffectedJobs[0] != job || !got.Active(time.Now()) {
		t.Fatalf("get: %+v %v", got, err)
	}
	q.ClearedAt = time.Now().UTC()
	q.Version = 99
	if err := repo.PutQuotaRecord(ctx, q, 5); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale version: %v", err)
	}
	if err := repo.PutQuotaRecord(ctx, q, 1); err != nil {
		t.Fatal(err)
	}
	got, _ = repo.GetQuotaRecord(ctx, own.WorkspaceID, "claude", "acct", "model-x")
	if got.Version != 2 || got.Active(time.Now()) {
		t.Fatalf("cleared: %+v", got)
	}
	if err := repo.PutQuotaRecord(ctx, q, 0); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("create over cleared hold: %v", err)
	}
	if _, err := repo.GetQuotaRecord(ctx, newID[domain.WorkspaceID](), "claude", "acct", "model-x"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cross-workspace get: %v", err)
	}
	if list, err := repo.ListQuotaRecords(ctx, own.WorkspaceID); err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}

	u := domain.UsageObservation{Ownership: own, RunID: newID[domain.RunID](), Seq: 1, Provider: "claude", ObservedAt: time.Now(), Known: true, Value: 3}
	if err := repo.RecordUsage(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordUsage(ctx, u); err != nil {
		t.Fatalf("duplicate usage not ignored: %v", err)
	}
}

func TestChat(t *testing.T) {
	ctx := context.Background()
	repo := postgres.NewChatRepo(postgres.New(pgtest.New(t)))
	ws := newID[domain.WorkspaceID]()
	alice, bob := newID[domain.UserID](), newID[domain.UserID]()
	route := domain.ReplyRoute{Source: domain.SourceDiscord, Destination: "dm1", Private: true,
		Recipient: domain.ExternalIdentity{Provider: "discord", Subject: "42", DisplayName: "A"}}
	user := func(owner domain.UserID, key string) domain.ChatMessage {
		return domain.ChatMessage{Ownership: domain.Ownership{WorkspaceID: ws, OwnerID: owner}, Role: domain.ChatUser,
			Content: "hi", Source: domain.SourceRef{Source: domain.SourceDiscord, Key: key}, Route: route}
	}

	m1, created, err := repo.AppendChatMessage(ctx, user(alice, "k1"))
	if err != nil || !created || m1.Seq != 1 || m1.Status != domain.ChatPending {
		t.Fatalf("append: %+v %v %v", m1, created, err)
	}
	dup, created, err := repo.AppendChatMessage(ctx, user(alice, "k1"))
	if err != nil || created || dup.ID != m1.ID {
		t.Fatalf("dedup: %+v %v %v", dup, created, err)
	}
	reply, _, err := repo.AppendChatMessage(ctx, domain.ChatMessage{Ownership: m1.Ownership, Role: domain.ChatAssistant,
		Status: domain.ChatCompleted, Content: "yo", ReplyTo: m1.ID, Route: route})
	if err != nil || reply.Seq != 2 {
		t.Fatalf("reply: %+v %v", reply, err)
	}
	got, err := repo.GetChatMessage(ctx, ws, alice, m1.ID)
	if err != nil || got.Route != route || got.Source.Key != "k1" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := repo.GetChatMessage(ctx, ws, bob, m1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner read: %v", err)
	}
	if l, _ := repo.ListChatMessages(ctx, ws, bob, 0, 10); len(l) != 0 {
		t.Fatalf("other owner list: %v", l)
	}

	m1.Status, m1.CompletedAt = domain.ChatCompleted, time.Now().UTC()
	if err := repo.UpdateChatMessage(ctx, m1); err != nil {
		t.Fatal(err)
	}
	bobMsg := m1
	bobMsg.OwnerID = bob
	if err := repo.UpdateChatMessage(ctx, bobMsg); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other owner update: %v", err)
	}

	bad := user(alice, "np")
	bad.Route.Private = false
	if _, _, err := repo.AppendChatMessage(ctx, bad); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("non-private route accepted: %v", err)
	}
	bad = user(alice, "nd")
	bad.Route.Destination = ""
	if _, _, err := repo.AppendChatMessage(ctx, bad); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty destination accepted: %v", err)
	}

	// A source key claimed by another owner conflicts without revealing it.
	if _, _, err := repo.AppendChatMessage(ctx, user(bob, "k1")); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("cross-owner key: %v", err)
	}
	var raceErrs [6]error
	var rg sync.WaitGroup
	for i := range raceErrs {
		owner := alice
		if i%2 == 1 {
			owner = bob
		}
		rg.Go(func() { _, _, raceErrs[i] = repo.AppendChatMessage(ctx, user(owner, "race")) })
	}
	rg.Wait()
	for _, err := range raceErrs {
		if err != nil && !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("race error is not a conflict: %v", err)
		}
	}
	if l, _ := repo.ListChatMessages(ctx, ws, bob, 0, 10); len(l) > 0 && len(l) != 1 {
		t.Fatalf("bob transcript: %v", l)
	}
	aliceBefore, _ := repo.ListChatMessages(ctx, ws, alice, 0, 100)
	nBefore := len(aliceBefore)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if _, _, err := repo.AppendChatMessage(ctx, user(alice, "c"+string(rune('a'+i)))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	all, err := repo.ListChatMessages(ctx, ws, alice, 0, 100)
	if err != nil || len(all) != nBefore+8 {
		t.Fatalf("list: %d %v", len(all), err)
	}
	for i, m := range all {
		if m.Seq != int64(i+1) {
			t.Fatalf("seq gap at %d: %d", i, m.Seq)
		}
	}
	page, _ := repo.ListChatMessages(ctx, ws, alice, 4, 2)
	if len(page) != 2 || page[0].Seq != 2 || page[1].Seq != 3 {
		t.Fatalf("page: %+v", page)
	}
}

func TestLeaseAcquireWaitsForRowLock(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	repo := postgres.NewLeaseRepo(postgres.New(pool))
	ws, owner := newID[domain.WorkspaceID](), newID[domain.UserID]()
	key := domain.LeaseKey{WorkspaceID: ws, Kind: "job", ID: "j1"}
	l, err := repo.AcquireLease(ctx, key, owner, "a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	expire := `UPDATE orch_leases SET expires_at = now() - interval '1 second'`
	lock := func() pgx.Tx {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM orch_leases FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	if _, err := pool.Exec(ctx, expire); err != nil {
		t.Fatal(err)
	}

	// A takeover blocked by a lock computes its deadline after the lock clears.
	tx := lock()
	type res struct {
		l   domain.Lease
		err error
	}
	done := make(chan res, 1)
	go func() {
		l, err := repo.AcquireLease(ctx, key, owner, "b", 10*time.Second)
		done <- res{l, err}
	}()
	time.Sleep(500 * time.Millisecond)
	var released time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.l.ExpiresAt.Before(released.Add(10*time.Second)) {
		t.Fatalf("takeover deadline %v before lock release %v + ttl: %v", r.l.ExpiresAt, released, r.err)
	}

	// A renewal that loses the race to a takeover must fail, not extend it.
	if _, err := pool.Exec(ctx, expire); err != nil {
		t.Fatal(err)
	}
	tx = lock()
	renew := make(chan error, 1)
	go func() {
		_, err := repo.RenewLease(ctx, key, r.l.Token, time.Minute)
		renew <- err
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := tx.Exec(ctx, `UPDATE orch_leases SET token = token + 1, expires_at = now() + interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-renew; !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale renew after takeover: %v (first token %d)", err, l.Token)
	}
}
