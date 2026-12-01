package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
)

func TestDisablePrincipal(t *testing.T) {
	e := newWorkEnv(t)
	store := postgres.NewStore(e.db)
	principals := postgres.NewPrincipalStore(e.db)
	e.must(store.Users().CreateUser(e.ctx, domain.User{ID: e.own.OwnerID}))
	p := domain.Principal{
		ID: genID[domain.PrincipalID](), UserID: e.own.OwnerID,
		Provider: domain.ProviderDiscord, ExternalSubject: "123",
	}
	e.must(principals.CreatePrincipal(e.ctx, p))

	abort := errors.New("abort unlink")
	err := store.InTx(e.ctx, func(tx context.Context) error {
		if err := principals.DisablePrincipal(tx, p.ID, e.now); err != nil {
			return err
		}
		return abort
	})
	e.wantKind(err, abort, "")
	got, err := principals.PrincipalByExternal(e.ctx, p.Provider, p.ExternalSubject)
	e.must(err)
	if !got.Active() {
		t.Fatal("rolled-back disable deactivated principal")
	}

	e.must(principals.DisablePrincipal(e.ctx, p.ID, e.now))
	e.must(principals.DisablePrincipal(e.ctx, p.ID, e.now.Add(time.Second)))
	got, err = principals.PrincipalByExternal(e.ctx, p.Provider, p.ExternalSubject)
	e.must(err)
	if got.Active() || got.ID != p.ID || !got.DisabledAt.Equal(e.now) {
		t.Fatalf("disabled identity = %+v", got)
	}
	p.ID = genID[domain.PrincipalID]()
	e.wantKind(principals.CreatePrincipal(e.ctx, p), domain.ErrConflict, "")
	e.wantKind(principals.DisablePrincipal(e.ctx, p.ID, e.now), domain.ErrNotFound, "")
}
