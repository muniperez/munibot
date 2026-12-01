package postgres_test

import (
	"context"
	"errors"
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
