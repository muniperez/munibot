// Package ports defines the interfaces between MuniBot's control plane and
// its adapters: repositories, transactions, queue, notifications,
// authentication and authorization, Git worktrees, sandboxes, GitHub
// delivery, the worker registry, the clock, and ID generation. It also
// defines [ControlPlane], the inbound port every channel adapter calls.
//
// Conventions for all ports:
//   - Workspace-owned reads and mutations take the caller's WorkspaceID and
//     return domain.ErrNotFound for records outside it. The only
//     cross-workspace reads are in [RecoveryScanner], which is not part of
//     [Store] and is wired into the recovery loop alone.
//   - Errors are domain typed errors (see domain.Error); adapters wrap
//     underlying errors with %w and mark transient failures retryable.
//   - Methods called with a context from [TxRunner.InTx] participate in that
//     transaction. Queue enqueues in a transaction commit atomically with it.
//   - Versioned records use compare-and-swap: Update methods take the
//     expected prior version and return domain.ErrConflict on mismatch.
//     Writes by lease holders also take a domain.Fence, checked atomically
//     with the write, so a holder whose lease expired or was taken over
//     cannot commit.
//   - Secrets never appear in port arguments or results; use references.
//
// In-memory fakes live in internal/ports/portstest.
package ports

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
)

// Clock supplies the current time. Leases, gate expiry, and quota deadlines
// compare against Now.
type Clock interface {
	Now() time.Time
}

// IDGenerator creates new unique identifiers.
type IDGenerator interface {
	NewUUID() uuid.UUID
}

// NewID returns a new typed entity ID, e.g. ports.NewID[domain.JobID](g).
func NewID[T domain.AnyID](g IDGenerator) T { return domain.IDFromUUID[T](g.NewUUID()) }

// TxRunner runs fn in a single database transaction. The context passed to
// fn carries the transaction; repositories and Queue calls made with it are
// part of the transaction. If fn returns an error, the transaction is rolled
// back and the error is returned. Nested calls join the outer transaction.
type TxRunner interface {
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// SystemClock is the production Clock.
type SystemClock struct{}

// Now returns time.Now().
func (SystemClock) Now() time.Time { return time.Now() }

// RandomIDs is the production IDGenerator, producing random (v4) UUIDs.
type RandomIDs struct{}

// NewUUID returns a random UUID.
func (RandomIDs) NewUUID() uuid.UUID { return uuid.New() }
