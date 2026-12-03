// Package portstest provides deterministic in-memory fakes of the ports in
// internal/ports for unit tests of services and adapters.
//
// [Store] implements every repository, [ports.TxRunner], and [ports.Queue]
// with real transaction semantics: changes and enqueued wake-ups made inside
// InTx are rolled back when the callback fails. All workspace-scoped reads
// return domain.ErrNotFound across workspaces, and versioned updates enforce
// compare-and-swap, matching the contracts the Postgres store must satisfy.
package portstest

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// Clock is a manually controlled clock. The zero value starts at the Unix
// epoch; use NewClock for a specific time.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock returns a clock set to t.
func NewClock(t time.Time) *Clock { return &Clock{now: t} }

// Now returns the current fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set sets the current time.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// IDs generates deterministic, sequential, non-nil UUIDs
// (00000000-0000-0000-0000-000000000001, ...).
type IDs struct {
	mu sync.Mutex
	n  uint64
}

// NewUUID returns the next sequential UUID.
func (g *IDs) NewUUID() uuid.UUID {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	var u uuid.UUID
	for i := 0; i < 8; i++ {
		u[15-i] = byte(g.n >> (8 * i))
	}
	return u
}
