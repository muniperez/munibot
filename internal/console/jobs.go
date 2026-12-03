package console

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// JobsReader is the dashboard's read-only subset of the work repository ports.
type JobsReader interface {
	ListJobs(context.Context, domain.WorkspaceID, ports.JobFilter) ([]domain.Job, error)
	GetJob(context.Context, domain.WorkspaceID, domain.JobID) (domain.Job, error)
	GetPlan(context.Context, domain.WorkspaceID, domain.JobID, int) (domain.Plan, error)
	ListRuns(context.Context, domain.WorkspaceID, domain.JobID) ([]domain.Run, error)
	GetRun(context.Context, domain.WorkspaceID, domain.RunID) (domain.Run, error)
	ListJobEvents(context.Context, domain.WorkspaceID, domain.JobID, int64) ([]domain.JobEvent, error)
	ListWorkerEvents(context.Context, domain.WorkspaceID, domain.RunID, int64, int) ([]domain.WorkerEvent, error)
}

// JobsLifecycle is the dashboard's mutating subset of ports.ControlPlane.
// Its "console" binding must resolve to the workspace selected by the console.
type JobsLifecycle interface {
	DecideGate(context.Context, ports.GateDecisionInput) (ports.JobStatus, error)
	CancelJob(context.Context, ports.JobActionInput) (ports.JobStatus, error)
}

//go:embed templates/jobs.html static/jobs/*
var jobsFS embed.FS

const (
	jobsListLimit  = 100
	jobsEventLimit = 100
)

type jobsModule struct {
	reader    JobsReader
	lifecycle JobsLifecycle
	pollEvery time.Duration
	fragment  *template.Template
}

// NewJobs contributes the jobs dashboard to the console. The work repository
// and control plane are supplied by the composition root.
func NewJobs(reader JobsReader, lifecycle JobsLifecycle) Module {
	return &jobsModule{
		reader: reader, lifecycle: lifecycle, pollEvery: 2 * time.Second,
		fragment: template.Must(template.ParseFS(jobsFS, "templates/jobs.html")),
	}
}

func (m *jobsModule) RegisterRoutes(r *Router) {
	if m.reader == nil || m.lifecycle == nil {
		panic("console: jobs requires a reader and lifecycle")
	}
	if err := r.AddTemplates(jobsFS, "templates/jobs.html"); err != nil {
		panic(err)
	}
	static, err := fs.Sub(jobsFS, "static/jobs")
	if err != nil {
		panic(err)
	}
	r.Static("jobs", static)
	r.AddNav(NavItem{Label: "Jobs", Path: "/jobs"})
	for _, path := range []string{"/jobs", "/jobs/{job}", "/jobs/{job}/runs/{run}"} {
		r.HandleFunc("GET "+path, domain.ActionRead, func(w http.ResponseWriter, req *http.Request) {
			m.page(r, w, req)
		})
		r.HandleFunc("GET "+path+"/events", domain.ActionRead, m.stream)
	}
	r.HandleFunc("POST /jobs/{job}/decision", domain.ActionDecideGate, m.act(false))
	r.HandleFunc("POST /jobs/{job}/cancel", domain.ActionCancelJob, m.act(true))
}

type jobsTarget struct {
	workspace domain.WorkspaceID
	job       domain.JobID
	run       domain.RunID
}

func jobsScope(req *http.Request) (jobsTarget, error) {
	s, ok := SessionFrom(req.Context())
	if !ok || s.WorkspaceID.IsZero() {
		return jobsTarget{}, domain.ErrPermissionDenied
	}
	t := jobsTarget{workspace: s.WorkspaceID}
	var err error
	if job := req.PathValue("job"); job != "" {
		t.job, err = domain.ParseID[domain.JobID](job)
		if err != nil {
			return t, domain.ErrNotFound
		}
	}
	if run := req.PathValue("run"); run != "" {
		t.run, err = domain.ParseID[domain.RunID](run)
		if err != nil {
			return t, domain.ErrNotFound
		}
	}
	return t, nil
}

func (t jobsTarget) path() string {
	path := "/jobs"
	if !t.job.IsZero() {
		path += "/" + t.job.String()
	}
	if !t.run.IsZero() {
		path += "/runs/" + t.run.String()
	}
	return path
}

func (m *jobsModule) list(ctx context.Context, ws domain.WorkspaceID) ([]domain.Job, error) {
	jobs, err := m.reader.ListJobs(ctx, ws, ports.JobFilter{Limit: jobsListLimit})
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	scoped := make([]domain.Job, 0, len(jobs))
	for _, j := range jobs {
		if j.WorkspaceID == ws {
			scoped = append(scoped, j)
		}
	}
	return scoped, nil
}

func (m *jobsModule) job(ctx context.Context, t jobsTarget) (domain.Job, error) {
	job, err := m.reader.GetJob(ctx, t.workspace, t.job)
	if err != nil {
		return domain.Job{}, fmt.Errorf("get job: %w", err)
	}
	if job.WorkspaceID != t.workspace || job.ID != t.job {
		return domain.Job{}, domain.ErrNotFound
	}
	return job, nil
}

func (m *jobsModule) run(ctx context.Context, t jobsTarget) (domain.Run, error) {
	run, err := m.reader.GetRun(ctx, t.workspace, t.run)
	if err != nil {
		return domain.Run{}, fmt.Errorf("get run: %w", err)
	}
	if run.WorkspaceID != t.workspace || run.JobID != t.job || run.ID != t.run {
		return domain.Run{}, domain.ErrNotFound
	}
	return run, nil
}

func (m *jobsModule) runs(ctx context.Context, t jobsTarget) ([]domain.Run, error) {
	runs, err := m.reader.ListRuns(ctx, t.workspace, t.job)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	scoped := make([]domain.Run, 0, len(runs))
	for _, run := range runs {
		if run.WorkspaceID == t.workspace && run.JobID == t.job {
			scoped = append(scoped, run)
		}
	}
	return scoped, nil
}

type jobsPage struct {
	Title, Path, FragmentURL, StreamURL, CSRFToken string
	Jobs                                           []domain.Job
	Job                                            *domain.Job
	Plan                                           *domain.Plan
	PreviousPlan, NextPlan                         int
	Gate                                           *domain.Gate
	GateEvent, CancelEvent                         string
	Runs                                           []domain.Run
	Run                                            *domain.Run
	JobEvents                                      []domain.JobEvent
	WorkerEvents                                   []domain.WorkerEvent
}

func (m *jobsModule) page(router *Router, w http.ResponseWriter, req *http.Request) {
	t, err := jobsScope(req)
	if err != nil {
		jobsError(w, req, err)
		return
	}
	revision := 0
	if raw := req.URL.Query().Get("plan"); raw != "" {
		revision, err = strconv.Atoi(raw)
		if err != nil || revision < 1 || t.job.IsZero() || !t.run.IsZero() {
			jobsError(w, req, domain.ErrInvalid)
			return
		}
	}
	s, _ := SessionFrom(req.Context())
	p := jobsPage{
		Title: "Jobs", Path: t.path(), FragmentURL: t.path() + "?fragment=1",
		StreamURL: t.path() + "/events", CSRFToken: s.CSRFToken,
	}
	if revision > 0 {
		p.FragmentURL += "&plan=" + strconv.Itoa(revision)
	}
	if err := m.loadPage(req.Context(), t, revision, &p); err != nil {
		jobsError(w, req, err)
		return
	}
	if req.URL.Query().Get("fragment") != "1" {
		router.Render(w, req, http.StatusOK, "jobs", p)
		return
	}
	var body bytes.Buffer
	if err := m.fragment.ExecuteTemplate(&body, "jobs-content", p); err != nil {
		jobsError(w, req, fmt.Errorf("render jobs fragment: %w", err))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body.Bytes())
}

func (m *jobsModule) loadPage(ctx context.Context, t jobsTarget, revision int, p *jobsPage) error {
	var err error
	if t.job.IsZero() {
		p.Jobs, err = m.list(ctx, t.workspace)
		return err
	}
	job, err := m.job(ctx, t)
	if err != nil {
		return err
	}
	p.Job = &job
	if !t.run.IsZero() {
		run, err := m.run(ctx, t)
		if err != nil {
			return err
		}
		p.Title, p.Run = "Worker run", &run
		return m.loadWorkerEvents(ctx, t, p)
	}
	p.Title = "Job details"
	if err := m.loadPlan(ctx, t, revision, p); err != nil {
		return err
	}
	p.Runs, err = m.runs(ctx, t)
	if err != nil {
		return err
	}
	events, err := m.reader.ListJobEvents(ctx, t.workspace, t.job, max(0, job.EventSeq-jobsEventLimit))
	if err != nil {
		return fmt.Errorf("list job events: %w", err)
	}
	for _, e := range events {
		if e.WorkspaceID == t.workspace && e.JobID == t.job && e.Seq <= job.EventSeq {
			p.JobEvents = append(p.JobEvents, e)
		}
	}
	if job.State.Terminal() || job.CancellationPending() {
		return nil
	}
	p.CancelEvent, err = jobsNewEvent()
	if err != nil {
		return err
	}
	if job.State == domain.JobAwaitingApproval && job.Gate != nil && p.Plan != nil &&
		p.Plan.Revision == job.Gate.PlanRevision {
		p.Gate = job.Gate
		p.GateEvent, err = jobsNewEvent()
	}
	return err
}

func (m *jobsModule) loadPlan(ctx context.Context, t jobsTarget, revision int, p *jobsPage) error {
	if revision == 0 {
		revision = p.Job.PlanRevision
	}
	if revision == 0 {
		return nil
	}
	if revision > p.Job.PlanRevision {
		return domain.ErrNotFound
	}
	plan, err := m.reader.GetPlan(ctx, t.workspace, t.job, revision)
	if err != nil {
		return fmt.Errorf("get plan: %w", err)
	}
	if plan.WorkspaceID != t.workspace || plan.JobID != t.job || plan.Revision != revision {
		return domain.ErrNotFound
	}
	p.Plan = &plan
	if revision > 1 {
		p.PreviousPlan = revision - 1
	}
	if revision < p.Job.PlanRevision {
		p.NextPlan = revision + 1
	}
	return nil
}

func (m *jobsModule) loadWorkerEvents(ctx context.Context, t jobsTarget, p *jobsPage) error {
	events, err := m.reader.ListWorkerEvents(ctx, t.workspace, t.run, max(0, p.Run.LastEventSeq-jobsEventLimit), jobsEventLimit)
	if err != nil {
		return fmt.Errorf("list worker events: %w", err)
	}
	for _, e := range events {
		if e.WorkspaceID == t.workspace && e.RunID == t.run && e.Seq <= p.Run.LastEventSeq {
			p.WorkerEvents = append(p.WorkerEvents, e)
		}
	}
	return nil
}

func jobsNewEvent() (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("generate console event ID: %w", err)
	}
	return id.String(), nil
}

func (m *jobsModule) act(cancel bool) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		m.submit(w, req, cancel)
	}
}

func (m *jobsModule) submit(w http.ResponseWriter, req *http.Request, cancel bool) {
	t, err := jobsScope(req)
	if err != nil {
		jobsError(w, req, err)
		return
	}
	if _, err := m.job(req.Context(), t); err != nil {
		jobsError(w, req, err)
		return
	}
	if err := req.ParseForm(); err != nil {
		jobsError(w, req, domain.Permanent(domain.KindInvalid, "invalid_form", "invalid job action form", err))
		return
	}
	id, err := uuid.Parse(req.PostForm.Get("event_id"))
	if err != nil || id == uuid.Nil {
		jobsError(w, req, domain.ErrInvalid)
		return
	}
	s, _ := SessionFrom(req.Context())
	in := ports.Inbound{
		Identity: s.Identity,
		Binding:  ports.Binding{Source: domain.SourceConsole, Key: "console"},
		Event:    domain.SourceRef{Source: domain.SourceConsole, Key: "jobs/" + t.job.String() + "/" + id.String()},
	}
	if cancel {
		in.Event.Key += "/cancel"
		_, err = m.lifecycle.CancelJob(req.Context(), ports.JobActionInput{Inbound: in, JobID: t.job})
	} else {
		kind := domain.GateKind(req.PostForm.Get("kind"))
		token := req.PostForm.Get("token")
		decision := domain.GateDecision(req.PostForm.Get("decision"))
		if (kind != domain.GatePlan && kind != domain.GatePublish) || token == "" ||
			(decision != domain.GateApprove && decision != domain.GateReject) {
			jobsError(w, req, domain.ErrInvalid)
			return
		}
		in.Event.Key += "/" + string(kind) + "/" + string(decision)
		_, err = m.lifecycle.DecideGate(req.Context(), ports.GateDecisionInput{
			Inbound: in, JobID: t.job, Kind: kind, Token: token, Decision: decision,
		})
	}
	if err != nil {
		jobsError(w, req, fmt.Errorf("submit job action: %w", err))
		return
	}
	http.Redirect(w, req, t.path(), http.StatusSeeOther)
}

func jobsError(w http.ResponseWriter, req *http.Request, err error) {
	status := http.StatusInternalServerError
	switch domain.KindOf(err) {
	case domain.KindInvalid:
		status = http.StatusBadRequest
	case domain.KindNotFound:
		status = http.StatusNotFound
	case domain.KindUnauthenticated:
		status = http.StatusUnauthorized
	case domain.KindPermissionDenied:
		status = http.StatusForbidden
	case domain.KindFailedPrecondition, domain.KindConflict:
		http.Error(w, "The job may have changed. Return to the job and reload before trying again.", http.StatusConflict)
		return
	case domain.KindUnavailable:
		status = http.StatusServiceUnavailable
	default:
		if req.Context().Err() == nil {
			slog.ErrorContext(req.Context(), "console jobs request failed", "route", req.Pattern, "error_code", domain.CodeOf(err))
		}
	}
	http.Error(w, http.StatusText(status), status)
}
