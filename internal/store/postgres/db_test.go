package postgres_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

func TestWithTx(t *testing.T) {
	ctx := context.Background()
	db := postgres.New(pgtest.New(t))
	if _, err := db.Pool().Exec(ctx, `CREATE TABLE tx_probe (n int)`); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := db.Pool().QueryRow(ctx, `SELECT count(*) FROM tx_probe`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	errBoom := errors.New("boom")
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.Querier(ctx).Exec(ctx, `INSERT INTO tx_probe VALUES (1)`); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) || count() != 0 {
		t.Fatalf("expected rollback, err=%v count=%d", err, count())
	}

	err = db.WithTx(ctx, func(ctx context.Context) error {
		return db.WithTx(ctx, func(ctx context.Context) error {
			_, err := db.Querier(ctx).Exec(ctx, `INSERT INTO tx_probe VALUES (2)`)
			return err
		})
	})
	if err != nil || count() != 1 {
		t.Fatalf("expected commit, err=%v count=%d", err, count())
	}
}

func TestWithTxIgnoresOtherPoolsTx(t *testing.T) {
	ctx := context.Background()
	a := postgres.New(pgtest.New(t))
	b := postgres.New(pgtest.New(t))
	err := a.WithTx(ctx, func(ctx context.Context) error {
		if b.Querier(ctx) != postgres.Querier(b.Pool()) {
			t.Error("other pool's Querier reused ambient tx")
		}
		return b.WithTx(ctx, func(ctx context.Context) error {
			if _, err := b.Querier(ctx).Exec(ctx, `CREATE TABLE only_b (n int)`); err != nil {
				return err
			}
			return errors.New("rollback b")
		})
	})
	if err == nil {
		t.Fatal("expected error")
	}
	var n int
	if err := b.Pool().QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename='only_b'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expected b rollback, n=%d err=%v", n, err)
	}
}

func TestWithTxRollsBackOnPanic(t *testing.T) {
	ctx := context.Background()
	db := postgres.New(pgtest.New(t))
	func() {
		defer func() { _ = recover() }()
		_ = db.WithTx(ctx, func(ctx context.Context) error {
			_, _ = db.Querier(ctx).Exec(ctx, `CREATE TABLE panic_probe (n int)`)
			panic("boom")
		})
	}()
	var n int
	if err := db.Pool().QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename='panic_probe'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expected rollback, n=%d err=%v", n, err)
	}
}

func TestNewPoolErrorHidesDSN(t *testing.T) {
	_, err := postgres.NewPool(context.Background(), "postgres://u:s3cretpw@host:notaport/db")
	if err == nil || strings.Contains(err.Error(), "s3cretpw") {
		t.Fatalf("unsafe error: %v", err)
	}
}

func TestMigrateFS(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.New(t)
	// pgtest already applied the embedded migrations; start the probe run
	// from a clean goose history so its low version isn't out of order.
	if _, err := pool.Exec(ctx, `DROP TABLE goose_db_version`); err != nil {
		t.Fatal(err)
	}
	fsys := os.DirFS("testdata/migrations")
	for range 2 {
		if err := postgres.MigrateFS(ctx, pool, fsys); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM migrate_probe`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}
