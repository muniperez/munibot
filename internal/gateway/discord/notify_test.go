package discord

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/google/uuid"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

const testBot = "bot-1"

// fakeAPI is an in-memory Discord. Messages are stored oldest first per channel.
type fakeAPI struct {
	mu       sync.Mutex
	nextID   int
	msgs     map[string][]*discordgo.Message
	threads  map[string]string
	archived map[string]bool
	// failOnce maps an operation to an error returned by its next call.
	failOnce map[string]error
	// sendThenFail makes the next send create the message but return an error,
	// like a lost response.
	sendThenFail bool
	unarchives   int
	sends        []sentMessage
	edits        []*discordgo.MessageEdit
}

type sentMessage struct {
	channel string
	data    *discordgo.MessageSend
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		msgs:     map[string][]*discordgo.Message{},
		threads:  map[string]string{},
		archived: map[string]bool{},
		failOnce: map[string]error{},
	}
}

func (f *fakeAPI) fail(op string) error {
	err := f.failOnce[op]
	delete(f.failOnce, op)
	return err
}

func (f *fakeAPI) newID() string {
	f.nextID++
	return fmt.Sprintf("m%d", f.nextID)
}

func (f *fakeAPI) add(channel, author, content string) *discordgo.Message {
	m := &discordgo.Message{ID: f.newID(), ChannelID: channel, Content: content, Author: &discordgo.User{ID: author, Bot: author == testBot}, Timestamp: time.Now()}
	f.msgs[channel] = append(f.msgs[channel], m)
	return m
}

func (f *fakeAPI) addFiller(channel string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.add(channel, "user-2", "chatter")
	}
}

func (f *fakeAPI) ChannelMessages(channelID string, limit int, beforeID, _, _ string, _ ...discordgo.RequestOption) ([]*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("list"); err != nil {
		return nil, err
	}
	all := f.msgs[channelID]
	end := len(all)
	if beforeID != "" {
		for i, m := range all {
			if m.ID == beforeID {
				end = i
			}
		}
	}
	var out []*discordgo.Message
	for i := end - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, all[i])
	}
	return out, nil
}

func (f *fakeAPI) ChannelMessage(channelID, messageID string, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.msgs[channelID] {
		if m.ID == messageID {
			if tid, ok := f.threads[messageID]; ok {
				m.Thread = &discordgo.Channel{ID: tid}
			}
			return m, nil
		}
	}
	return nil, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}}
}

func (f *fakeAPI) ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.archived[channelID] {
		return nil, archivedErr()
	}
	if err := f.fail("send"); err != nil {
		return nil, err
	}
	f.sends = append(f.sends, sentMessage{channel: channelID, data: data})
	m := f.add(channelID, testBot, data.Content)
	m.Components = data.Components
	if f.sendThenFail {
		f.sendThenFail = false
		return nil, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusInternalServerError}}
	}
	return m, nil
}

func (f *fakeAPI) ChannelMessageEditComplex(e *discordgo.MessageEdit, _ ...discordgo.RequestOption) (*discordgo.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.archived[e.Channel] {
		return nil, archivedErr()
	}
	if err := f.fail("edit"); err != nil {
		return nil, err
	}
	f.edits = append(f.edits, e)
	for _, m := range f.msgs[e.Channel] {
		if m.ID == e.ID {
			m.Content = *e.Content
			m.Components = *e.Components
			return m, nil
		}
	}
	return nil, &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusNotFound}, Message: &discordgo.APIErrorMessage{Code: 10008}}
}

func (f *fakeAPI) ChannelEditComplex(channelID string, data *discordgo.ChannelEdit, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data.Archived != nil {
		f.archived[channelID] = *data.Archived
		f.unarchives++
	}
	return &discordgo.Channel{ID: channelID}, nil
}

func (f *fakeAPI) MessageThreadStartComplex(channelID, messageID string, _ *discordgo.ThreadStart, _ ...discordgo.RequestOption) (*discordgo.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("thread"); err != nil {
		return nil, err
	}
	tid := f.newID()
	f.threads[messageID] = tid
	f.msgs[tid] = nil
	return &discordgo.Channel{ID: tid, ParentID: channelID}, nil
}

func archivedErr() error {
	return &discordgo.RESTError{
		Response: &http.Response{StatusCode: http.StatusBadRequest},
		Message:  &discordgo.APIErrorMessage{Code: 50083},
	}
}

// fakeStore enforces the Version check that StatusStore.Save promises.
type fakeStore struct {
	mu      sync.Mutex
	records map[domain.JobID]StatusRecord
}

func (s *fakeStore) Load(_ context.Context, _ domain.Ownership, jobID domain.JobID) (StatusRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[jobID]
	if !ok {
		return StatusRecord{}, domain.ErrNotFound
	}
	return rec, nil
}

func (s *fakeStore) Save(_ context.Context, rec StatusRecord) (StatusRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.records[rec.JobID]
	if (ok && stored.Version != rec.Version) || (!ok && rec.Version != 0) {
		return StatusRecord{}, domain.ErrConflict
	}
	rec.Version++
	s.records[rec.JobID] = rec
	return rec, nil
}

func (s *fakeStore) get(jobID domain.JobID) StatusRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records[jobID]
}

// fakeGates reports a single open gate for the test job.
type fakeGates struct {
	open     bool
	instance GateInstance
}

func (g fakeGates) OpenGate(context.Context, domain.Ownership, domain.JobID, domain.GateKind) (GateInstance, bool, error) {
	return g.instance, g.open, nil
}

var (
	testOwnership = domain.Ownership{
		WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.MustParse("00000000-0000-4000-8000-000000000001")),
		OwnerID:     domain.IDFromUUID[domain.UserID](uuid.MustParse("00000000-0000-4000-8000-000000000002")),
	}
	testJob    = domain.IDFromUUID[domain.JobID](uuid.MustParse("11111111-2222-4333-8444-555555555555"))
	otherJob   = domain.IDFromUUID[domain.JobID](uuid.MustParse("66666666-2222-4333-8444-555555555555"))
	testGateID = GateID(testJob, domain.GatePlan)
)

type harness struct {
	api   *fakeAPI
	store *fakeStore
	n     *Notifier
}

func newHarness(t *testing.T, gates fakeGates) harness {
	t.Helper()
	h := harness{
		api:   newFakeAPI(),
		store: &fakeStore{records: map[domain.JobID]StatusRecord{testJob: {Ownership: testOwnership, JobID: testJob, ChannelID: "status-channel"}}},
	}
	n, err := NewNotifier(Config{API: h.api, Store: h.store, Gates: gates, BotUserID: testBot})
	if err != nil {
		t.Fatal(err)
	}
	h.n = n
	return h
}

func jobNote(seq int64, state domain.JobState) ports.JobNotification {
	return ports.JobNotification{Ownership: testOwnership, JobID: testJob, Seq: seq, State: state, Summary: fmt.Sprintf("seq %d", seq)}
}

func TestNotifyJobCreatesThreadThenEditsStatusInPlace(t *testing.T) {
	h := newHarness(t, fakeGates{})
	ctx := context.Background()
	if err := h.n.NotifyJob(ctx, jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if err := h.n.NotifyJob(ctx, jobNote(2, domain.JobValidating)); err != nil {
		t.Fatal(err)
	}

	rec := h.store.get(testJob)
	if rec.LastSeq != 2 || rec.AnchorMessageID == "" || rec.ThreadID == "" || rec.StatusMessageID == "" || !rec.PendingSince.IsZero() {
		t.Fatalf("record not fully persisted: %+v", rec)
	}
	if got := len(h.api.sends); got != 2 {
		t.Fatalf("want anchor and status message only, got %d sends", got)
	}
	if len(h.api.edits) != 1 || h.api.edits[0].ID != rec.StatusMessageID || h.api.edits[0].Channel != rec.ThreadID {
		t.Fatalf("second notification should edit the status message: %+v", h.api.edits)
	}
	if !strings.Contains(*h.api.edits[0].Content, "seq 2") {
		t.Fatalf("edit missing latest state: %q", *h.api.edits[0].Content)
	}
}

func TestNotifyJobIgnoresStaleAndNonDiscordJobs(t *testing.T) {
	h := newHarness(t, fakeGates{})
	ctx := context.Background()
	if err := h.n.NotifyJob(ctx, jobNote(5, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	sends, edits := len(h.api.sends), len(h.api.edits)
	for _, seq := range []int64{5, 3} {
		if err := h.n.NotifyJob(ctx, jobNote(seq, domain.JobRunning)); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.api.sends) != sends || len(h.api.edits) != edits {
		t.Fatal("stale or duplicate notification reached Discord")
	}

	other := jobNote(1, domain.JobRunning)
	other.JobID = otherJob
	if err := h.n.NotifyJob(ctx, other); err != nil {
		t.Fatalf("job without a status record should be skipped: %v", err)
	}
	if len(h.api.sends) != sends {
		t.Fatal("non-Discord job produced a Discord message")
	}
}

func TestNotifyJobResumesFromStoredIDsAfterTransientFailure(t *testing.T) {
	h := newHarness(t, fakeGates{})
	h.api.failOnce["thread"] = &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusTooManyRequests}}

	err := h.n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning))
	if !domain.IsRetryable(err) {
		t.Fatalf("rate limit should be retryable, got %v", err)
	}
	if h.store.get(testJob).AnchorMessageID == "" {
		t.Fatal("anchor should be saved before the thread step")
	}
	if err := h.n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if got := len(h.api.sends); got != 2 {
		t.Fatalf("retry duplicated the anchor: %d sends", got)
	}
}

func TestLostSendResponseAdoptsMessageAcrossPagesWithoutDuplicate(t *testing.T) {
	h := newHarness(t, fakeGates{})
	h.api.sendThenFail = true

	if err := h.n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); !domain.IsRetryable(err) {
		t.Fatalf("lost send should be retryable, got %v", err)
	}
	if rec := h.store.get(testJob); rec.AnchorMessageID != "" || rec.PendingSince.IsZero() {
		t.Fatalf("pending create should persist its window start, not an ID: %+v", rec)
	}
	h.api.addFiller("status-channel", 250)

	if err := h.n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	anchors := 0
	for _, m := range h.api.msgs["status-channel"] {
		if hasMarkerLine(m.Content, markerLine(testJob)) {
			anchors++
		}
	}
	if anchors != 1 {
		t.Fatalf("lost response duplicated the anchor: %d marked messages", anchors)
	}
}

func TestMarkerLookupAdoptsOnlyOwnExactMarkerLines(t *testing.T) {
	h := newHarness(t, fakeGates{})
	foreign := h.api.add("status-channel", "other-bot", anchorContent(testJob))
	foreign.Author.Bot = true
	h.api.add("status-channel", testBot, "see "+markerLine(testJob)+"x mention")

	if err := h.n.NotifyJob(context.Background(), jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if got := h.store.get(testJob).AnchorMessageID; got == foreign.ID || got == "" {
		t.Fatalf("adopted a message it does not own: anchor=%q foreign=%q", got, foreign.ID)
	}
}

func TestTruncationKeepsMarkerLine(t *testing.T) {
	h := newHarness(t, fakeGates{})
	note := jobNote(1, domain.JobRunning)
	note.Summary = strings.Repeat("y", 5000)
	if err := h.n.NotifyJob(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	status := h.api.sends[1].data.Content
	if n := len([]rune(status)); n > maxContentRunes {
		t.Fatalf("status exceeds Discord limit: %d runes", n)
	}
	if !hasMarkerLine(status, markerLine(testJob)) {
		t.Fatalf("truncation removed the marker line: %q", status[len(status)-80:])
	}
}

func TestArchivedThreadIsUnarchivedAndRetriedOnce(t *testing.T) {
	h := newHarness(t, fakeGates{})
	ctx := context.Background()
	if err := h.n.NotifyJob(ctx, jobNote(1, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	h.api.archived[h.store.get(testJob).ThreadID] = true

	if err := h.n.NotifyJob(ctx, jobNote(2, domain.JobRunning)); err != nil {
		t.Fatal(err)
	}
	if h.api.unarchives != 1 || h.store.get(testJob).LastSeq != 2 || len(h.api.edits) != 1 {
		t.Fatalf("archived thread not recovered: unarchives=%d edits=%d", h.api.unarchives, len(h.api.edits))
	}
}

func TestConcurrentNotificationsNeverRegressTheStatus(t *testing.T) {
	h := newHarness(t, fakeGates{})
	var wg sync.WaitGroup
	for seq := int64(1); seq <= 20; seq++ {
		wg.Add(1)
		go func(seq int64) {
			defer wg.Done()
			if err := h.n.NotifyJob(context.Background(), jobNote(seq, domain.JobRunning)); err != nil {
				t.Error(err)
			}
		}(seq)
	}
	wg.Wait()

	if got := h.store.get(testJob).LastSeq; got != 20 {
		t.Fatalf("last seq = %d, want 20", got)
	}
	last := h.api.sends[len(h.api.sends)-1].data.Content
	if len(h.api.edits) > 0 {
		last = *h.api.edits[len(h.api.edits)-1].Content
	}
	if !strings.Contains(last, "seq 20") {
		t.Fatalf("final Discord content is older than the newest sequence: %q", last)
	}
}

func TestGateButtonsBindToOpenGateInstance(t *testing.T) {
	gates := fakeGates{open: true, instance: GateInstance{GateID: testGateID, Revision: 3}}
	h := newHarness(t, gates)
	note := jobNote(1, domain.JobAwaitingApproval)
	note.GateKind = domain.GatePlan
	if err := h.n.NotifyJob(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	row := h.api.sends[1].data.Components[0].(discordgo.ActionsRow)
	gb, err := ParseGateButtonID(row.Components[0].(discordgo.Button).CustomID)
	if err != nil || gb.GateID != testGateID || gb.Revision != 3 || gb.Decision != domain.GateApprove {
		t.Fatalf("approve button does not bind the gate instance: %+v %v", gb, err)
	}

	closed := newHarness(t, fakeGates{})
	if err := closed.n.NotifyJob(context.Background(), note); err != nil {
		t.Fatal(err)
	}
	if got := closed.api.sends[1].data.Components; len(got) != 0 {
		t.Fatalf("closed gate should show no buttons, got %d rows", len(got))
	}
}

func TestNotifyChatDeliversOnlyToPrivateRouteInChunks(t *testing.T) {
	h := newHarness(t, fakeGates{})
	me := domain.ExternalIdentity{Provider: domain.ProviderDiscord, Subject: "u1"}
	route := domain.ReplyRoute{Source: domain.SourceDiscord, Destination: "dm-1", Recipient: me, Private: true}
	msg := domain.ChatMessage{Role: domain.ChatAssistant, Content: strings.Repeat("x", 4500)}

	if err := h.n.NotifyChat(context.Background(), ports.ChatReply{Message: msg, Route: route}); err != nil {
		t.Fatal(err)
	}
	if len(h.api.sends) != 3 {
		t.Fatalf("want 3 chunks for 4500 runes, got %d", len(h.api.sends))
	}
	for _, s := range h.api.sends {
		if s.channel != "dm-1" || len(s.data.AllowedMentions.Parse) != 0 {
			t.Fatalf("bad chat delivery to %s", s.channel)
		}
	}

	shared := route
	shared.Private = false
	err := h.n.NotifyChat(context.Background(), ports.ChatReply{Message: msg, Route: shared})
	if !errors.Is(err, domain.ErrPermissionDenied) || len(h.api.sends) != 3 {
		t.Fatalf("shared destination should be refused, got %v", err)
	}
}

func TestClassifyRetryableOnlyForRateLimitsAndServerErrors(t *testing.T) {
	forbidden := &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusForbidden}}
	if err := classify("c", "op", forbidden); domain.IsRetryable(err) {
		t.Fatal("403 should not be retryable")
	}
	server := &discordgo.RESTError{Response: &http.Response{StatusCode: http.StatusBadGateway}}
	if err := classify("c", "op", server); !domain.IsRetryable(err) {
		t.Fatal("5xx should be retryable")
	}
}
