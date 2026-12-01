package queue

import (
	"errors"
	"testing"

	"github.com/riverqueue/river"

	"github.com/muniperez/munibot/internal/domain"
)

func TestClassifyCancelsPermanentFailuresOnly(t *testing.T) {
	cause := errors.New("record gone")

	var cancel *river.JobCancelError
	if err := classify(domain.Permanent(domain.KindFailedPrecondition, "stale", "stale", cause)); !errors.As(err, &cancel) {
		t.Fatalf("permanent failure not cancelled: %v", err)
	}
	if err := classify(domain.Transient(domain.KindUnavailable, "db", "db down", cause)); errors.As(err, &cancel) {
		t.Fatalf("transient failure cancelled: %v", err)
	}
	if err := classify(cause); errors.As(err, &cancel) {
		t.Fatalf("plain error cancelled: %v", err)
	}
}
