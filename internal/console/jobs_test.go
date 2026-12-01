package console

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

type dashboardRepo struct {
	ws       domain.WorkspaceID
	job      domain.Job
	foreign  domain.Job
	run      domain.Run
	wrongRun domain.Run
	eventSeq atomic.Int64
}

func (d *dashboardRepo) check(ctx context.Context, ws domain.WorkspaceID) error {
	if ws != d.ws {
		return domain.ErrPermissionDenied
	}
	return ctx.Err()
}

func (d *dashboardRepo) ListJobs(ctx context.Context, ws domain.WorkspaceID, _ ports.JobFilter) ([]domain.Job, error) {
	return []domain.Job{d.job, d.foreign}, d.check(ctx, ws)
}

func (d *dashboardRepo) GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (domain.Job, error) {
	switch id {
	case d.job.ID:
		return d.job, d.check(ctx, ws)
	case d.foreign.ID:
		return d.foreign, d.check(ctx, ws)
	default:
		return domain.Job{}, domain.ErrNotFound
	}
}

func (d *dashboardRepo) GetPlan(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, revision int) (domain.Plan, error) {
	return domain.Plan{
		JobID: id, Ownership: d.job.Ownership, Revision: revision,
		Document: domain.PlanDocument{Summary: "Review <untrusted> plan", Acceptance: []string{"Check tests"}},
	}, d.check(ctx, ws)
}

func (d *dashboardRepo) GetRun(ctx context.Context, ws domain.WorkspaceID, id domain.RunID) (domain.Run, error) {
	if id == d.wrongRun.ID {
		return d.wrongRun, d.check(ctx, ws)
	}
	if id != d.run.ID {
		return domain.Run{}, domain.ErrNotFound
	}
	r := d.run
	r.LastEventSeq = d.eventSeq.Load()
	return r, d.check(ctx, ws)
}

func (d *dashboardRepo) ListRuns(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) ([]domain.Run, error) {
	r, err := d.GetRun(ctx, ws, d.run.ID)
	return []domain.Run{r, d.wrongRun}, err
}

func (d *dashboardRepo) ListJobEvents(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, _ int64) ([]domain.JobEvent, error) {
	return []domain.JobEvent{
		{JobID: id, Ownership: d.job.Ownership, Seq: 1, To: d.job.State, Reason: "plan_gate_opened"},
		{JobID: id, Ownership: d.foreign.Ownership, Seq: 1, Reason: "foreign-event"},
	}, d.check(ctx, ws)
}

func (d *dashboardRepo) ListWorkerEvents(ctx context.Context, ws domain.WorkspaceID, id domain.RunID, after int64, _ int) ([]domain.WorkerEvent, error) {
	var out []domain.WorkerEvent
	for seq, latest := after+1, d.eventSeq.Load(); seq <= latest; seq++ {
		out = append(out, domain.WorkerEvent{RunID: id, Ownership: d.job.Ownership, Seq: seq, Kind: "Progress", Summary: "<worker output>\nnext line"})
	}
	return out, d.check(ctx, ws)
}

type dashboardLifecycle struct {
	decisions []ports.GateDecisionInput
	cancels   []ports.JobActionInput
	err       error
}

func (f *dashboardLifecycle) DecideGate(_ context.Context, in ports.GateDecisionInput) (ports.JobStatus, error) {
	f.decisions = append(f.decisions, in)
	return ports.JobStatus{}, f.err
}

func (f *dashboardLifecycle) CancelJob(_ context.Context, in ports.JobActionInput) (ports.JobStatus, error) {
	f.cancels = append(f.cancels, in)
	return ports.JobStatus{}, f.err
}

func jobsFixture(t *testing.T, authed bool) (*fixture, *dashboardRepo, *dashboardLifecycle) {
	t.Helper()
	f := newFixture(t, authed, nil)
	d := &dashboardRepo{ws: f.ws}
	d.job = domain.Job{
		ID: domain.IDFromUUID[domain.JobID](uuid.New()), Ownership: domain.Ownership{WorkspaceID: f.ws, OwnerID: f.user.ID},
		State: domain.JobAwaitingApproval, Version: 2, EventSeq: 1, PlanRevision: 2,
		Policy: domain.PolicySnapshot{Approval: domain.PolicyPlanAndPublish},
		Gate:   &domain.Gate{Kind: domain.GatePublish, Token: "synthetic-gate", GateBinding: domain.GateBinding{PlanRevision: 2, ValidatedHeadSHA: "synthetic-head"}},
	}
	d.foreign = domain.Job{
		ID:        domain.IDFromUUID[domain.JobID](uuid.New()),
		Ownership: domain.Ownership{WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New())},
	}
	d.run = domain.Run{
		ID: domain.IDFromUUID[domain.RunID](uuid.New()), JobID: d.job.ID, Ownership: d.job.Ownership,
		Kind: domain.RunWorker, Attempt: 1, Version: 1, Status: domain.RunRunning,
	}
	d.wrongRun = domain.Run{
		ID: domain.IDFromUUID[domain.RunID](uuid.New()), JobID: d.foreign.ID, Ownership: d.job.Ownership,
	}
	lifecycle := &dashboardLifecycle{}
	m := NewJobs(d, lifecycle).(*jobsModule)
	m.pollEvery = 10 * time.Millisecond
	f.srv.Register(m)
	return f, d, lifecycle
}

func TestJobsRequiresAuthorization(t *testing.T) {
	for _, authed := range []bool{false, true} {
		f, d, _ := jobsFixture(t, authed)
		want := http.StatusUnauthorized
		if authed {
			want = http.StatusForbidden
		}
		job := "/jobs/" + d.job.ID.String()
		for _, path := range []string{"/jobs", "/jobs/events", job, job + "?fragment=1", job + "/events",
			job + "/runs/" + d.run.ID.String(), job + "/runs/" + d.run.ID.String() + "/events"} {
			if w := f.do(http.MethodGet, path, nil, ""); w.Code != want {
				t.Errorf("GET %s: got %d, want %d", path, w.Code, want)
			}
		}
	}
}

func TestJobsWorkspaceAndPlanReview(t *testing.T) {
	f, d, _ := jobsFixture(t, true)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	job := "/jobs/" + d.job.ID.String()
	run := job + "/runs/" + d.run.ID.String()
	foreign := "/jobs/" + d.foreign.ID.String()
	wrongRun := job + "/runs/" + d.wrongRun.ID.String()
	w := f.do(http.MethodGet, "/jobs?workspace="+d.foreign.WorkspaceID.String(), nil, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), job) || strings.Contains(w.Body.String(), foreign) {
		t.Fatalf("incorrect job listing: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{foreign, foreign + "/events", wrongRun, wrongRun + "/events"} {
		if w := f.do(http.MethodGet, path, nil, ""); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: got %d, want 404", path, w.Code)
		}
	}
	detail := f.do(http.MethodGet, job, nil, "")
	checkJobsPage(t, detail, "Review &lt;untrusted&gt; plan", "Check tests", "plan_gate_opened", run, "Approve publish", "synthetic-head",
		`hx-get="`+job+`?fragment=1"`, `data-stream="`+job+`/events"`)
	for _, unexpected := range []string{"foreign-event", wrongRun, "<untrusted>"} {
		if strings.Contains(detail.Body.String(), unexpected) {
			t.Errorf("detail unexpectedly contains %q", unexpected)
		}
	}
	previous := f.do(http.MethodGet, job+"?plan=1&fragment=1", nil, "")
	checkJobsPage(t, previous, "revision 1", "Next revision")
	if body := previous.Body.String(); strings.Contains(body, "synthetic-gate") || strings.Contains(body, "<!doctype") {
		t.Fatalf("historical fragment contains full layout or current gate: %s", body)
	}
	d.eventSeq.Store(1)
	checkJobsPage(t, f.do(http.MethodGet, run, nil, ""), "Recent worker events", "&lt;worker output&gt;", "next line")
}

func TestJobsActionsRequireGrantAndCSRF(t *testing.T) {
	f, d, lifecycle := jobsFixture(t, true)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	job := "/jobs/" + d.job.ID.String()
	page := f.do(http.MethodGet, job, nil, "")
	checkJobsPage(t, page, "Approval required", "Cancel job")
	fields := regexp.MustCompile(`name="event_id" value="([^"]+)"`).FindAllStringSubmatch(page.Body.String(), -1)
	if len(fields) != 2 {
		t.Fatalf("expected event IDs for gate and cancellation")
	}
	gate := url.Values{"event_id": {fields[0][1]}, "kind": {"publish"}, "decision": {"approve"}, "token": {d.job.Gate.Token}}
	cancel := url.Values{"event_id": {fields[1][1]}}
	post := func(path string, form url.Values, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := f.do(http.MethodPost, path, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, form.Encode())
		if w.Code != want {
			t.Fatalf("POST %s = %d, want %d: %s", path, w.Code, want, w.Body)
		}
		return w
	}
	csrf := f.srv.csrfToken(f.user.ID)
	gate.Set("csrf_token", csrf)
	cancel.Set("csrf_token", csrf)
	post(job+"/decision", gate, http.StatusForbidden)
	post(job+"/cancel", cancel, http.StatusForbidden)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionDecideGate, domain.ActionCancelJob)
	gate.Del("csrf_token")
	post(job+"/decision", gate, http.StatusForbidden)
	gate.Set("csrf_token", csrf)
	post("/jobs/"+d.foreign.ID.String()+"/cancel", cancel, http.StatusNotFound)
	if len(lifecycle.cancels)+len(lifecycle.decisions) != 0 {
		t.Fatal("unauthorized action called lifecycle")
	}
	if w := post(job+"/decision", gate, http.StatusSeeOther); w.Header().Get("Location") != job {
		t.Fatalf("unexpected redirect to %q", w.Header().Get("Location"))
	}
	post(job+"/decision", gate, http.StatusSeeOther)
	gate.Set("decision", "reject")
	gate.Set("token", "stale-rendered-gate")
	lifecycle.err = domain.ErrFailedPrecondition
	post(job+"/decision", gate, http.StatusConflict)
	lifecycle.err = nil
	post(job+"/cancel", cancel, http.StatusSeeOther)
	in := lifecycle.decisions[0]
	if in.JobID != d.job.ID || in.Kind != domain.GatePublish || in.Decision != domain.GateApprove ||
		in.Token != d.job.Gate.Token || in.Identity.Subject != "u1" || in.Binding != (ports.Binding{Source: domain.SourceConsole, Key: "console"}) ||
		in.Event.Source != domain.SourceConsole || in.Event.Key == "" {
		t.Fatalf("invalid lifecycle decision: %+v", in)
	}
	if in.Event.Key != lifecycle.decisions[1].Event.Key || in.Event.Key == lifecycle.decisions[2].Event.Key ||
		lifecycle.decisions[2].Token != "stale-rendered-gate" || lifecycle.decisions[2].Decision != domain.GateReject {
		t.Fatal("replay key or submitted gate candidate was lost")
	}
	if len(lifecycle.cancels) != 1 || lifecycle.cancels[0].JobID != d.job.ID || lifecycle.cancels[0].Binding != in.Binding {
		t.Fatal("cancel did not use console lifecycle binding and workspace-scoped job")
	}
}

func TestJobsStreamUpdatesAndStopsOnDisconnect(t *testing.T) {
	f, d, _ := jobsFixture(t, true)
	f.authz.Allow(f.user.ID, f.ws, domain.ActionRead)
	run := "/jobs/" + d.job.ID.String() + "/runs/" + d.run.ID.String()
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f.h.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+run+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("bad stream response: %s %v", res.Status, res.Header)
	}
	scanner := bufio.NewScanner(res.Body)
	readUpdate := func() {
		t.Helper()
		for _, want := range []string{"event: jobs-update", "data: refresh", ""} {
			if !scanner.Scan() || scanner.Text() != want {
				t.Fatalf("stream got %q, want %q (err %v)", scanner.Text(), want, scanner.Err())
			}
		}
	}
	readUpdate()
	d.eventSeq.Store(2)
	readUpdate()
	if err := res.Body.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream handler did not exit after the client disconnected")
	}
}

func checkJobsPage(t *testing.T, w *httptest.ResponseRecorder, wants ...string) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", w.Code, w.Body)
	}
	for _, want := range wants {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %q in %s", want, w.Body)
		}
	}
}
