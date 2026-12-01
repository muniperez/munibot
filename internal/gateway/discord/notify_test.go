package discord

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

type fakeSession struct {
	nextID   int
	channels map[string][]*discordgo.Message
	threads  map[string]string
	sends    []sentMessage
	edits    []*discordgo.MessageEdit
	// failOnce maps an operation name to an error returned by its next call.
	failOnce map[string]error
}

type sentMessage struct {
	channel string
	data    *discordgo.MessageSend
}

func newFakeSession() *fakeSession {
	return &fakeSession{
		channels: map[string][]*discordgo.Message{},
		threads:  map[string]string{},
		failOnce: map[string]error{},
	}
}

func (f *fakeSession) fail(op string) error {
	err := f.failOnce[op]
	delete(f.failOnce, op)
	return err
}

func (f *fakeSession) id() string {
	f.nextID++
	return fmt.Sprintf("m%d", f.nextID)
}

func (f *fakeSession) ChannelMessages(channelID string, _ int, _, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	if err := f.fail("list"); err != nil {
		return nil, err
	}
	return f.channels[channelID], nil
}

func (f *fakeSession) ChannelMessage(channelID, messageID string, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	for _, m := range f.channels[channelID] {
		if m.ID == messageID {
			if tid, ok := f.threads[messageID]; ok {
				m.Thread = &discordgo.Channel{ID: tid}
			}
			return m, nil
		}
	}
	return nil, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}}
}

func (f *fakeSession) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := f.fail("send"); err != nil {
		return nil, err
	}
	f.sends = append(f.sends, sentMessage{channel: channelID, data: data})
	m := &discordgo.Message{ID: f.id(), ChannelID: channelID, Content: data.Content, Author: &discordgo.User{Bot: true}, Components: data.Components}
	f.channels[channelID] = append(f.channels[channelID], m)
	return m, nil
}

func (f *fakeSession) ChannelMessageEditComplex(e *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	if err := f.fail("edit"); err != nil {
		return nil, err
	}
	f.edits = append(f.edits, e)
	for _, m := range f.channels[e.Channel] {
		if m.ID == e.ID {
			m.Content = *e.Content
			m.Components = *e.Components
			return m, nil
		}
	}
	return nil, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}, Message: &discordgo.APIErrorMessage{Code: 10008}}
}

func (f *fakeSession) MessageThreadStartComplex(channelID, messageID string, _ *discordgo.ThreadStart, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	if err := f.fail("thread"); err != nil {
		return nil, err
	}
	tid := f.id()
	f.threads[messageID] = tid
	f.channels[tid] = nil
	return &discordgo.Channel{ID: tid, ParentID: channelID}, nil
}

// fakeStore keeps records in memory and reports ErrNotFound for unknown jobs.
type fakeStore struct {
	records map[domain.JobID]StatusRecord
	saves   int
}

func (s *fakeStore) Load(_ context.Context, _ domain.Ownership, jobID domain.JobID) (StatusRecord, error) {
	rec, ok := s.records[jobID]
	if !ok {
		return StatusRecord{}, domain.ErrNotFound
	}
	return rec, nil
}

func (s *fakeStore) Save(_ context.Context, rec StatusRecord) error {
	s.saves++
	s.records[rec.JobID] = rec
	return nil
}

var (
	testOwnership = domain.Ownership{
		WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.MustParse("00000000-0000-4000-8000-000000000001")),
		OwnerID:     domain.IDFromUUID[domain.UserID](uuid.MustParse("00000000-0000-4000-8000-000000000002")),
	}
	testJob = domain.IDFromUUID[domain.JobID](uuid.MustParse("11111111-2222-4333-8444-555555555555"))
)

func newTestNotifier(t *testing.T, sess *fakeSession, store *fakeStore) *Notifier {
	t.Helper()
	n, err := NewNotifier(Config{Session: sess, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func discordJobStore() *fakeStore {
	return &fakeStore{records: map[domain.JobID]StatusRecord{
		testJob: {Ownership: testOwnership, JobID: testJob, ChannelID: "status-channel"},
	}}
}

func jobNote(seq int64, state domain.JobState) ports.JobNotification {
	return ports.JobNotification{Ownership: testOwnership, JobID: testJob, Seq: seq, State: state, Summary: "step " + string(state)}
}

func TestNotifyJobCreatesThreadThenEditsStatusInPlace(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)

	if err := n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if err := n.NotifyJob(context.Background(), jobNote(2, domain.JobValidating)); err != nil {
		t.Fatal(err)
	}

	rec := store.records[testJob]
	if rec.LastSeq != 2 || rec.AnchorMessageID == "" || rec.ThreadID == "" || rec.StatusMessageID == "" {
		t.Fatalf("record not fully persisted: %+v", rec)
	}
	if got := len(sess.sends); got != 2 {
		t.Fatalf("want anchor and status message only, got %d sends", got)
	}
	if len(sess.edits) != 1 || sess.edits[0].ID != rec.StatusMessageID || sess.edits[0].Channel != rec.ThreadID {
		t.Fatalf("second notification should edit the status message, edits=%+v", sess.edits)
	}
	if !strings.Contains(*sess.edits[0].Content, "validating") {
		t.Fatalf("edit missing latest state: %q", *sess.edits[0].Content)
	}
}

func TestNotifyJobIgnoresStaleAndNonDiscordJobs(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)
	if err := n.NotifyJob(context.Background(), jobNote(5, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	sends, edits := len(sess.sends), len(sess.edits)

	if err := n.NotifyJob(context.Background(), jobNote(5, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if err := n.NotifyJob(context.Background(), jobNote(3, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if len(sess.sends) != sends || len(sess.edits) != edits {
		t.Fatal("stale or duplicate notification reached Discord")
	}

	other := jobNote(1, domain.JobRunning)
	other.JobID = domain.IDFromUUID[domain.JobID](uuid.MustParse("66666666-2222-4333-8444-555555555555"))
	if err := n.NotifyJob(context.Background(), other); err != nil {
		t.Fatalf("job without a status record should be skipped: %v", err)
	}
	if len(sess.sends) != sends {
		t.Fatal("non-Discord job produced a Discord message")
	}
}

func TestNotifyJobResumesFromStoredIDsAfterTransientFailure(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)
	sess.failOnce["thread"] = &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusTooManyRequests}}

	err := n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning))
	if !domain.IsRetryable(err) {
		t.Fatalf("rate limit should be retryable, got %v", err)
	}
	if store.records[testJob].AnchorMessageID == "" {
		t.Fatal("anchor should be persisted before the thread step")
	}

	if err := n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if got := len(sess.sends); got != 2 {
		t.Fatalf("retry duplicated the anchor: %d sends", got)
	}
}

func TestNotifyJobReusesAnchorFoundByMarkerAfterLostRecord(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)
	if err := n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	anchor := store.records[testJob].AnchorMessageID

	// Simulate a crash after the anchor was sent but before its ID was saved.
	rec := store.records[testJob]
	rec.AnchorMessageID, rec.ThreadID, rec.StatusMessageID = "", "", ""
	store.records[testJob] = rec

	if err := n.NotifyJob(context.Background(), jobNote(2, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if got := store.records[testJob].AnchorMessageID; got != anchor {
		t.Fatalf("anchor not reconciled by marker: got %q want %q", got, anchor)
	}
	if got := len(sess.channels["status-channel"]); got != 1 {
		t.Fatalf("expected no new anchor message, have %d", got)
	}
}

func TestNotifyJobRecreatesDeletedStatusMessage(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)
	if err := n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	thread := store.records[testJob].ThreadID
	sess.channels[thread] = nil

	err := n.NotifyJob(context.Background(), jobNote(2, domain.JobRunning))
	if !domain.IsRetryable(err) {
		t.Fatalf("deleted status message should be retried, got %v", err)
	}
	if store.records[testJob].StatusMessageID != "" {
		t.Fatal("deleted status message ID should be cleared")
	}
	if err := n.NotifyJob(context.Background(), jobNote(2, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if store.records[testJob].LastSeq != 2 {
		t.Fatal("retry should record the delivered sequence")
	}
}

func TestNotifyJobRedactsSecretsAndAddsGateButtons(t *testing.T) {
	sess, store := newFakeSession(), discordJobStore()
	n := newTestNotifier(t, sess, store)
	gh := "ghp_" + strings.Repeat("a", 36)
	note := jobNote(1, domain.JobAwaitingApproval)
	note.Summary = "token=supersecretvalue used " + gh
	note.GateKind = domain.GatePlan

	if err := n.NotifyJob(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	status := sess.sends[1]
	if strings.Contains(status.data.Content, gh) || strings.Contains(status.data.Content, "supersecretvalue") {
		t.Fatalf("secret leaked into Discord content: %q", status.data.Content)
	}
	if len(status.data.Components) != 1 {
		t.Fatalf("gate should render approve/reject buttons, got %d rows", len(status.data.Components))
	}
	row := status.data.Components[0].(discordgo.ActionsRow)
	approve := row.Components[0].(discordgo.Button).CustomID
	if approve != GateCustomID(testJob, domain.GatePlan, domain.GateApprove) {
		t.Fatalf("unexpected approve custom ID %q", approve)
	}
	if status.data.AllowedMentions == nil || len(status.data.AllowedMentions.Parse) != 0 {
		t.Fatal("mentions must be disabled")
	}
}

func TestNotifyChatDeliversOnlyToPrivateRouteInChunks(t *testing.T) {
	sess := newFakeSession()
	n := newTestNotifier(t, sess, discordJobStore())
	me := domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u1"}
	route := domain.ReplyRoute{Source: domain.SourceDiscord, Destination: "dm-1", Recipient: me, Private: true}
	msg := domain.ChatMessage{Role: domain.ChatAssistant, Content: strings.Repeat("x", 4500)}

	if err := n.NotifyChat(context.Background(), ports.ChatReply{Message: msg, Route: route}); err != nil {
		t.Fatal(err)
	}
	if len(sess.sends) != 3 {
		t.Fatalf("want 3 chunks for 4500 runes, got %d", len(sess.sends))
	}
	for _, s := range sess.sends {
		if s.channel != "dm-1" || len(s.data.Content) > maxContentRunes || len(s.data.AllowedMentions.Parse) != 0 {
			t.Fatalf("bad chat delivery: channel=%s len=%d", s.channel, len(s.data.Content))
		}
	}

	shared := route
	shared.Private = false
	err := n.NotifyChat(context.Background(), ports.ChatReply{Message: msg, Route: shared})
	if !errors.Is(err, domain.ErrPermissionDenied) {
		t.Fatalf("shared destination should be refused, got %v", err)
	}
	if len(sess.sends) != 3 {
		t.Fatal("refused reply reached Discord")
	}
}

func TestClassifyPermanentClientErrors(t *testing.T) {
	forbidden := &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}}
	if err := classify("c", "op", forbidden); domain.IsRetryable(err) {
		t.Fatal("403 should not be retryable")
	}
	server := &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusBadGateway}}
	if err := classify("c", "op", server); !domain.IsRetryable(err) {
		t.Fatal("5xx should be retryable")
	}
}
