package acp_test

import (
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers/acp"
)

func TestAuthCacheExpiryScopeAndInvalidation(t *testing.T) {
	now := time.Unix(1000, 0)
	c := acp.NewAuthCache(0, func() time.Time { return now })
	c.Remember("acct", "1.0.0", c.Begin("acct"))
	if !c.Fresh("acct", "1.0.0") || c.Fresh("other", "1.0.0") || c.Fresh("acct", "1.0.1") {
		t.Fatal("cache must be scoped to account and version")
	}
	now = now.Add(acp.DefaultAuthCacheTTL - time.Second)
	if !c.Fresh("acct", "1.0.0") {
		t.Fatal("entry expired early")
	}
	now = now.Add(time.Second)
	if c.Fresh("acct", "1.0.0") {
		t.Fatal("entry outlived TTL")
	}
	c.Remember("acct", "1.0.0", c.Begin("acct"))
	c.Invalidate("acct")
	if c.Fresh("acct", "1.0.0") {
		t.Fatal("invalidate kept entry")
	}
	off := acp.NewAuthCache(-1, nil)
	off.Remember("acct", "1.0.0", 0)
	if off.Fresh("acct", "1.0.0") {
		t.Fatal("negative TTL must disable caching")
	}

	gen := c.Begin("acct")
	c.Invalidate("acct")
	c.Remember("acct", "1.0.0", gen)
	if c.Fresh("acct", "1.0.0") {
		t.Fatal("probe that began before invalidation restored a stale result")
	}
}
