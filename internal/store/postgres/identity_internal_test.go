package postgres

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/muniperez/munibot/internal/domain"
)

func TestMapErrSerializationFailureIsRetryableConflict(t *testing.T) {
	err := mapErr("op", &pgconn.PgError{Code: pgSerializationFail})
	if !errors.Is(err, domain.ErrConflict) || !domain.IsRetryable(err) {
		t.Fatalf("got %v", err)
	}
}
