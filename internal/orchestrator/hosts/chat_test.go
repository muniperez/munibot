package hosts

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

func (f *fixture) chatRun() domain.Run {
	return domain.Run{
		ID: ports.NewID[domain.RunID](f.ids), Ownership: f.job.Ownership, Kind: domain.RunChat, Attempt: 1,
		Version: 1, Status: domain.RunRunning, Selected: selectedRoute(selection()),
	}
}

func chatRequest(f *fixture, run domain.Run) workers.StartRequest {
	return workers.StartRequest{
		Provider: fake.Provider, Transport: fake.Headless, Model: "test-model",
		WorkspaceID: workers.WorkspaceID(run.WorkspaceID.String()), TaskID: "chat-msg",
		AttemptID: workers.AttemptID(run.ID.String()), Prompt: "hello", CredentialRef: account,
		WorkingDir:      "/host/chat",
		RepositoryScope: []string{"leaked"},
		Policy:          workers.PolicyContext{Role: workers.RoleManager},
	}
}

func TestStartChatHostsTurnInJoblessSandbox(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, []workers.Event{{Kind: workers.EventAssistantMessage, Text: "hi"}})
	run := f.chatRun()
	sess, err := f.h.StartChat(f.ctx, run, chatRequest(f, run))
	f.must(err)
	for range sess.Events() {
	}
	f.must(sess.Close())

	if len(f.boxes.specs) != 1 || len(f.binder.bound) != 1 {
		t.Fatalf("sandboxes %d, bound %d", len(f.boxes.specs), len(f.binder.bound))
	}
	spec := f.boxes.specs[f.binder.bound[0].ID]
	want := ports.ResourceOwner{WorkspaceID: run.WorkspaceID, RunID: run.ID}
	if spec.Owner != want || spec.WorktreePath != "" || !spec.ReadOnly || spec.Image != "munibot/session:test" ||
		spec.Provider != string(fake.Provider) || spec.CredentialRef != string(account) {
		t.Fatalf("chat sandbox spec = %+v", spec)
	}
	req := f.binder.reqs[0]
	if req.WorkingDir != "/workspace" || req.RepositoryScope != nil || req.Prompt != "hello" {
		t.Fatalf("chat request = %+v", req)
	}

	f.must(f.h.ReleaseChat(f.ctx, run))
	if f.boxes.live() != 0 {
		t.Fatal("chat sandbox not removed")
	}
	f.must(f.h.ReleaseChat(f.ctx, run)) // idempotent
}

func TestStartChatRejectsJobRunsAndRouteDrift(t *testing.T) {
	f := newFixture(t, domain.JobPlanning)
	job := f.chatRun()
	job.JobID = f.job.ID
	if _, err := f.h.StartChat(f.ctx, job, chatRequest(f, job)); err == nil {
		t.Fatal("job run accepted as chat")
	}
	drift := f.chatRun()
	drift.Selected.Model = "other-model"
	if _, err := f.h.StartChat(f.ctx, drift, chatRequest(f, drift)); err == nil {
		t.Fatal("route drift accepted")
	}
	if len(f.boxes.specs) != 0 {
		t.Fatal("rejected chat created a sandbox")
	}
}

func TestReleaseChatFailsClosed(t *testing.T) {
	f := newFixture(t, domain.JobPlanning)
	run := f.chatRun()
	other := f.chatRun()
	mine, _ := f.boxes.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: ports.ResourceOwner{WorkspaceID: run.WorkspaceID, RunID: run.ID}})
	theirs, _ := f.boxes.CreateSandbox(f.ctx, ports.SandboxSpec{Owner: ports.ResourceOwner{WorkspaceID: other.WorkspaceID, RunID: other.ID}})

	f.boxes.stopErr = errors.New("engine unavailable")
	if err := f.h.ReleaseChat(f.ctx, run); err == nil {
		t.Fatal("unconfirmed stop reported as released")
	}
	f.boxes.stopErr = nil

	end := f.h.launchingKey(chatKey(ChatOwner(run)))
	if err := f.h.ReleaseChat(f.ctx, run); err == nil {
		t.Fatal("release confirmed during an in-flight creation")
	}
	if err := f.h.Sessions().ConfirmStopped(f.ctx, run); err == nil {
		t.Fatal("recovery stop confirmed during an in-flight creation")
	}
	end()

	f.must(f.h.ReleaseChat(f.ctx, run))
	if _, ok := f.boxes.boxes[mine.ID]; ok {
		t.Fatal("own chat sandbox kept")
	}
	if _, ok := f.boxes.boxes[theirs.ID]; !ok || f.boxes.stopped[theirs.ID] {
		t.Fatal("another chat run's sandbox was touched")
	}
}

func TestStartChatRecordsDurableLaunchIntent(t *testing.T) {
	f := newFixture(t, domain.JobPlanning, []workers.Event{{Kind: workers.EventAssistantMessage, Text: "hi"}})
	intents := &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	f.h.d.Intents = intents
	run := f.chatRun()
	owner := ChatOwner(run)

	sess, err := f.h.StartChat(f.ctx, run, chatRequest(f, run))
	f.must(err)
	if intents.len() != 0 {
		t.Fatal("successful create left its intent")
	}
	for range sess.Events() {
	}
	f.must(sess.Close())
	f.must(f.h.ReleaseChat(f.ctx, run))

	// An ambiguous create keeps its intent and blocks stop confirmation
	// until the grace window passes, even after a restart.
	f.boxes.createErr = errors.New("connection lost")
	if _, err := f.h.StartChat(f.ctx, run, chatRequest(f, run)); err == nil {
		t.Fatal("create failure not reported")
	}
	f.boxes.createErr = nil
	if intents.len() != 1 {
		t.Fatalf("ambiguous create must keep its intent, have %d", intents.len())
	}
	if got, _ := intents.ListChatLaunches(f.ctx, owner.WorkspaceID, run.ID); len(got) != 1 || got[0].Owner != owner {
		t.Fatalf("intent owner = %+v", got)
	}
	d := f.h.d
	restarted, err := New(d, f.h.o)
	f.must(err)
	if err := restarted.Sessions().ConfirmStopped(f.ctx, run); domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("ConfirmStopped with a fresh intent = %v, want launch_unsettled", err)
	}
	f.clock.Advance(restarted.o.LaunchTimeout + time.Second)
	f.must(restarted.Sessions().ConfirmStopped(f.ctx, run))
	if intents.len() != 0 {
		t.Fatal("expired intent not settled")
	}
}

func TestChatLaunchRegistryStaysBoundedAndReleaseHonorsIntents(t *testing.T) {
	f := newFixture(t, domain.JobPlanning)
	intents := &memIntents{m: map[uuid.UUID]LaunchIntent{}}
	f.h.d.Intents = intents
	for range 20 {
		run := f.chatRun()
		f.must(f.h.Sessions().ConfirmStopped(f.ctx, run))
		end, err := f.h.beginLaunch(f.ctx, ChatOwner(run))
		f.must(err)
		end(true)
	}
	if n := len(f.h.launches); n != 0 {
		t.Fatalf("launch registry kept %d idle entries", n)
	}

	run := f.chatRun()
	end, err := f.h.beginLaunch(f.ctx, ChatOwner(run))
	f.must(err)
	end(false) // ambiguous create keeps its intent
	if err := f.h.ReleaseChat(f.ctx, run); domain.CodeOf(err) != "launch_unsettled" {
		t.Fatalf("ReleaseChat with an unsettled intent = %v, want launch_unsettled", err)
	}
	f.clock.Advance(f.h.o.LaunchTimeout + time.Second)
	f.h.boot = f.h.boot.Add(-2 * f.h.o.LaunchTimeout)
	f.must(f.h.ReleaseChat(f.ctx, run))
	if intents.len() != 0 {
		t.Fatal("expired intent not settled on release")
	}
}
