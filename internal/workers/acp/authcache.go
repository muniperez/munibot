package acp

import (
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

// DefaultAuthCacheTTL is how long a positive sign-in result is reused.
const DefaultAuthCacheTTL = 10 * time.Minute

type authKey struct {
	account workers.CredentialRef
	version string
}

// AuthCache remembers positive sign-in results per account and CLI version
// for a short TTL so a live (model-call) sign-in probe does not run on every
// Capabilities call or session start. Only positive results are stored.
// Share one cache between a provider's probe and its Config.AuthCache: the
// worker invalidates it when a session reports an authentication error.
// It is safe for concurrent use.
type AuthCache struct {
	ttl time.Duration
	now func() time.Time

	mu      sync.Mutex
	entries map[authKey]time.Time
	gens    map[workers.CredentialRef]uint64
}

// AuthAccount scopes a credential reference so one process-wide cache can be
// shared across bindings: scope should identify provider and account home.
func AuthAccount(scope string, ref workers.CredentialRef) workers.CredentialRef {
	return workers.CredentialRef(scope + "\x00" + string(ref))
}

// NewAuthCache returns a cache. A zero ttl uses DefaultAuthCacheTTL and a
// negative ttl disables caching. A nil now uses time.Now.
func NewAuthCache(ttl time.Duration, now func() time.Time) *AuthCache {
	if ttl == 0 {
		ttl = DefaultAuthCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	return &AuthCache{ttl: ttl, now: now, entries: map[authKey]time.Time{}, gens: map[workers.CredentialRef]uint64{}}
}

// Fresh reports whether a positive result for account and version is unexpired.
func (c *AuthCache) Fresh(account workers.CredentialRef, version string) bool {
	if c == nil || c.ttl < 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.entries[authKey{account, version}]
	return ok && c.now().Before(exp)
}

// Begin returns the account's current generation. Capture it before a live
// probe and pass it to Remember so a result that raced with Invalidate is
// dropped.
func (c *AuthCache) Begin(account workers.CredentialRef) uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gens[account]
}

// Remember records a positive result for account and version unless the
// account was invalidated since gen was captured with Begin.
func (c *AuthCache) Remember(account workers.CredentialRef, version string, gen uint64) {
	if c == nil || c.ttl < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gens[account] != gen {
		return
	}
	now := c.now()
	for k, exp := range c.entries {
		if !now.Before(exp) {
			delete(c.entries, k)
		}
	}
	c.entries[authKey{account, version}] = now.Add(c.ttl)
}

// Invalidate drops the account's remembered results for every version and
// discards in-flight probe results begun earlier.
func (c *AuthCache) Invalidate(account workers.CredentialRef) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gens[account]++
	for k := range c.entries {
		if k.account == account {
			delete(c.entries, k)
		}
	}
}
