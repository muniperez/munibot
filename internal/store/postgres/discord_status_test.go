package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	"github.com/muniperez/munibot/internal/store/postgres"
)

func TestDiscordStatusStore(t *testing.T) {
	e := newWorkEnv(t)
	store := postgres.NewStore(e.db)
	p := e.project(100)
	jobFor := func(source domain.Source, key string) domain.Job {
		r, _, err := store.Requests().CreateRequest(e.ctx, domain.Request{
			ID: genID[domain.RequestID](), Ownership: e.own, ProjectID: p.ID, Text: "do it", ReceivedAt: e.now,
			Source: domain.SourceRef{Source: source, Key: key},
		})
		e.must(err)
		return e.job(p, r)
	}
	gateway := func(ws domain.WorkspaceID) *postgres.DiscordStatusStore {
		return postgres.NewDiscordStatusStore(postgres.New(e.pool), ws, []string{"123"})
	}
	s := gateway(e.own.WorkspaceID)
	j := jobFor(domain.SourceDiscord, "guild/1/channel/123/message/1")
	initial, err := s.Load(e.ctx, e.own, j.ID)
	e.must(err)
	if want := (discord.StatusRecord{Ownership: e.own, JobID: j.ID, ChannelID: "123"}); initial != want {
		t.Fatalf("initial status = %+v, want %+v", initial, want)
	}
	for _, excluded := range []domain.Job{
		jobFor(domain.SourceDiscord, "guild/1/channel/456/message/2"),
		jobFor(domain.SourceDiscord, "unexpected/key/with/123"),
		jobFor(domain.SourceGitHub, "guild/1/channel/123/message/1"),
	} {
		_, err := s.Load(e.ctx, e.own, excluded.ID)
		e.wantKind(err, domain.ErrNotFound, "")
	}
	wrong := e.own
	wrong.OwnerID = genID[domain.UserID]()
	_, err = s.Load(e.ctx, wrong, j.ID)
	e.wantKind(err, domain.ErrNotFound, "")

	rec := initial
	rec.PendingSince, rec.ThreadID = e.now, "thread-1"
	rec.AnchorMessageID, rec.StatusMessageID, rec.LastSeq = "anchor", "status", 10
	abort := errors.New("abort discord status")
	err = store.InTx(e.ctx, func(tx context.Context) error {
		if _, err := s.Save(tx, rec); err != nil {
			return err
		}
		if id, ok, err := s.JobForThread(tx, rec.ThreadID); err != nil || !ok || id != j.ID {
			t.Errorf("in-transaction thread = %v, %v, %v", id, ok, err)
		}
		return abort
	})
	e.wantKind(err, abort, "")
	if _, ok, err := s.JobForThread(e.ctx, rec.ThreadID); err != nil || ok {
		t.Fatalf("rolled-back thread still visible: %v, %v", ok, err)
	}

	got, err := s.Save(e.ctx, rec)
	e.must(err)
	rec.Version = 1
	if got != rec {
		t.Fatalf("saved status = %+v, want %+v", got, rec)
	}
	fresh := gateway(e.own.WorkspaceID)
	got, err = fresh.Load(e.ctx, e.own, j.ID)
	e.must(err)
	if got != rec {
		t.Fatalf("reloaded status = %+v, want %+v", got, rec)
	}
	if id, ok, err := fresh.JobForThread(e.ctx, rec.ThreadID); err != nil || !ok || id != j.ID {
		t.Fatalf("persisted thread = %v, %v, %v", id, ok, err)
	}
	outside := gateway(genID[domain.WorkspaceID]())
	_, err = outside.Load(e.ctx, e.own, j.ID)
	e.wantKind(err, domain.ErrNotFound, "")
	if _, ok, err := outside.JobForThread(e.ctx, rec.ThreadID); err != nil || ok {
		t.Fatalf("thread visible in another workspace: %v, %v", ok, err)
	}
	_, err = fresh.Save(e.ctx, initial)
	e.wantKind(err, domain.ErrConflict, "")

	got.PendingSince, got.LastSeq = initial.PendingSince, 2
	updated, err := fresh.Save(e.ctx, got)
	e.must(err)
	if updated.Version != 2 || updated.LastSeq != rec.LastSeq || !updated.PendingSince.IsZero() {
		t.Fatalf("update did not advance version, retain sequence and clear pending: %+v", updated)
	}
	_, err = s.Save(e.ctx, rec)
	e.wantKind(err, domain.ErrConflict, "")
}
