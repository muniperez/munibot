package seed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeToken = "synthetic-token-123456"

// fakeCloud is an in-memory provider keyed by resource name.
type fakeCloud struct {
	mu        sync.Mutex
	resources map[string]string
	creates   int
	nextID    int
}

func newFakeCloud() *fakeCloud { return &fakeCloud{resources: map[string]string{}} }

func (c *fakeCloud) lookup(name string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, ok := c.resources[name]
	return id, ok
}

func (c *fakeCloud) create(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	c.creates++
	id := fmt.Sprint(c.nextID)
	c.resources[name] = id
	return id
}

// resourceStage ensures one named resource exists in fakeCloud.
type resourceStage struct {
	name     string
	phase    State
	cloud    *fakeCloud
	blocking bool
	// applyHook runs before Apply's normal behavior; a non-nil error is
	// returned after the hook (and optionally after creating, see
	// createThenFail).
	applyHook      func(ctx context.Context, sc *StageContext) error
	createThenFail bool
	applies        int
}

func (s *resourceStage) Name() string { return s.name }
func (s *resourceStage) Phase() State { return s.phase }

func (s *resourceStage) Describe(_ context.Context, _ PlanContext) (StagePlan, error) {
	r := ResourcePlan{Kind: "server", Name: s.name, Action: ActionCreate, Desired: map[string]string{"type": "cx22"}}
	if id, ok := s.cloud.lookup(s.name); ok {
		r.Action, r.ExternalID = ActionReuse, id
	}
	sp := StagePlan{Resources: []ResourcePlan{r}}
	if s.blocking {
		sp.Checks = []Check{{Name: "api access", Status: CheckFailed, Blocking: true, Detail: "denied"}}
	}
	return sp, nil
}

func (s *resourceStage) Check(_ context.Context, _ *StageContext) (bool, error) {
	_, ok := s.cloud.lookup(s.name)
	return ok, nil
}

func (s *resourceStage) Apply(ctx context.Context, sc *StageContext) error {
	s.applies++
	var hookErr error
	if s.applyHook != nil {
		hookErr = s.applyHook(ctx, sc)
		if hookErr != nil && !s.createThenFail {
			return hookErr
		}
	}
	id := s.cloud.create(s.name)
	if err := sc.RecordResource(ctx, "server", s.name, id, true); err != nil {
		return err
	}
	if err := sc.RecordOutput(ctx, s.name+".id", id); err != nil {
		return err
	}
	return hookErr
}

type harness struct {
	t       *testing.T
	cloud   *fakeCloud
	journal Journal
	stages  []*resourceStage
	engine  *Engine
	sleeps  int
}

func newHarness(t *testing.T, journal Journal) *harness {
	t.Helper()
	h := &harness{t: t, cloud: newFakeCloud(), journal: journal}
	if h.journal == nil {
		h.journal = NewMemoryJournal()
	}
	h.stages = []*resourceStage{
		{name: "server", phase: StateProvisioning, cloud: h.cloud},
		{name: "daemon", phase: StateConfiguring, cloud: h.cloud},
	}
	h.rebuild()
	return h
}

// rebuild creates a fresh engine over the same journal, as a restarted
// process would.
func (h *harness) rebuild() {
	stages := make([]Stage, len(h.stages))
	for i, s := range h.stages {
		stages[i] = s
	}
	n := 0
	e, err := New(Config{
		Journal: h.journal,
		Stages:  stages,
		Secrets: SecretSourceFunc(func(context.Context, SecretRef) (Secret, error) { return NewSecret(fakeToken), nil }),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Retry:   RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		Sleep:   func(context.Context, time.Duration) error { h.sleeps++; return nil },
		NewRunID: func() string {
			n++
			return fmt.Sprintf("seed-test-%d-%d", time.Now().UnixNano(), n)
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = e
}

func testInputs() Inputs {
	return Inputs{
		InstanceID: "inst-1",
		Provider:   ProviderTarget{Name: "fake", Project: "demo", Region: "r1"},
		Access:     Access{Mode: AccessTailscale, NodeName: "munibot", Hostname: "munibot.example.ts.net"},
		Owner:      Owner{Method: "tailscale_whois"},
		Secrets:    []SecretRef{{Purpose: "api_token", Source: "env", Ref: "MUNIBOT_EXAMPLE_TOKEN"}},
	}
}

func (h *harness) plan() (*Plan, Digest) {
	h.t.Helper()
	p, d, err := h.engine.Plan(context.Background(), testInputs())
	if err != nil {
		h.t.Fatal(err)
	}
	return p, d
}

func (h *harness) status(runID string) *Run {
	h.t.Helper()
	r, err := h.engine.Status(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func alterDigest(d Digest) string {
	last := "0"
	if strings.HasSuffix(string(d), "0") {
		last = "1"
	}
	return string(d[:len(d)-1]) + last
}

func TestPlanIsReadOnlyAndRenders(t *testing.T) {
	h := newHarness(t, nil)
	p, d := h.plan()
	if h.cloud.creates != 0 {
		t.Fatalf("plan created %d resources", h.cloud.creates)
	}
	if r := h.status(p.RunID); r.State != StatePlanned || r.Digest != d || r.Approval != nil {
		t.Fatalf("run = %+v", r)
	}
	var buf bytes.Buffer
	if err := RenderPlan(&buf, p, d); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{string(d), ApprovalDisclosure, "create    server/server", "api_token from env", "none (no public application port)", "pending enrollment"} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered plan missing %q:\n%s", want, out)
		}
	}
}

func TestApplyRequiresExactFreshDigest(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	p, d := h.plan()
	other, otherDigest := h.plan()
	altered := alterDigest(d)

	for name, tc := range map[string]struct {
		digest string
		want   error
	}{
		"missing":   {"", ErrMissingDigest},
		"malformed": {"sha256:abc", ErrMalformedDigest},
		"altered":   {altered, ErrDigestMismatch},
		"other run": {string(otherDigest), ErrDigestMismatch},
	} {
		if _, err := h.engine.Apply(ctx, ApplyRequest{RunID: p.RunID, Digest: tc.digest}); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if h.cloud.creates != 0 {
		t.Fatal("rejected apply mutated provider state")
	}

	// Another actor creates the server after planning: the plan is stale.
	h.cloud.create("server")
	_, err := h.engine.Apply(ctx, ApplyRequest{RunID: other.RunID, Digest: string(otherDigest)})
	var stale *StaleError
	if !errors.As(err, &stale) || !errors.Is(err, ErrStalePlan) {
		t.Fatalf("stale apply err = %v", err)
	}
	if stale.Changes[0].Field != "stages[server].resources[server/server].action" {
		t.Fatalf("changes = %+v", stale.Changes)
	}
	var buf bytes.Buffer
	_ = RenderChanges(&buf, stale.Changes)
	if !strings.Contains(buf.String(), `"create" → "reuse"`) {
		t.Fatalf("render changes: %s", buf.String())
	}
	if h.status(other.RunID).State != StatePlanned {
		t.Fatal("stale apply changed run state")
	}
}

func TestApplyCompletesAndRecordsApproval(t *testing.T) {
	h := newHarness(t, nil)
	p, d := h.plan()
	run, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d), Actor: "local:tester"})
	if err != nil {
		t.Fatal(err)
	}
	if run.State != StateComplete || h.cloud.creates != 2 {
		t.Fatalf("state=%s creates=%d", run.State, h.cloud.creates)
	}
	r := h.status(p.RunID)
	if r.State != StateComplete || r.Approval == nil || r.Approval.Actor != "local:tester" || r.Approval.Digest != d {
		t.Fatalf("replayed run = %+v", r)
	}
	if len(r.CreatedResources()) != 2 || r.Outputs["server.id"] == "" {
		t.Fatalf("resources=%+v outputs=%+v", r.Resources, r.Outputs)
	}
	if _, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("re-apply of complete run: %v", err)
	}
}

func TestUncertainCreateIsReconciledNotDuplicated(t *testing.T) {
	h := newHarness(t, nil)
	h.stages[0].createThenFail = true
	h.stages[0].applyHook = func(context.Context, *StageContext) error {
		return Uncertain(errors.New("create request timed out"))
	}
	p, d := h.plan()
	run, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
	if err != nil {
		t.Fatal(err)
	}
	if h.stages[0].applies != 1 || h.cloud.creates != 2 || h.sleeps != 1 {
		t.Fatalf("applies=%d creates=%d sleeps=%d", h.stages[0].applies, h.cloud.creates, h.sleeps)
	}
	if rec := run.Stage("server"); rec.Status != StageSucceeded || !rec.Reconciled || rec.Attempts != 2 {
		t.Fatalf("stage record = %+v", rec)
	}
}

func TestInterruptedRunResumesFromFirstUnsatisfiedStage(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	h.stages[1].applyHook = func(ctx context.Context, _ *StageContext) error {
		cancel()
		return ctx.Err()
	}
	p, d := h.plan()
	if _, err := h.engine.Apply(ctx, ApplyRequest{RunID: p.RunID, Digest: string(d)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if r := h.status(p.RunID); r.State != StateConfiguring || r.Stage("daemon").Status != StageStarted {
		t.Fatalf("interrupted run = %s / %+v", r.State, r.Stage("daemon"))
	}

	h.stages[1].applyHook = nil
	h.rebuild()
	if _, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("apply on interrupted run: %v", err)
	}
	if _, err := h.engine.Resume(context.Background(), ApplyRequest{RunID: p.RunID, Digest: alterDigest(d)}); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("resume with wrong digest: %v", err)
	}
	run, err := h.engine.Resume(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
	if err != nil {
		t.Fatal(err)
	}
	if run.State != StateComplete || h.stages[0].applies != 1 || h.cloud.creates != 2 {
		t.Fatalf("state=%s server applies=%d creates=%d", run.State, h.stages[0].applies, h.cloud.creates)
	}
}

func TestResumeReappliesDriftedStage(t *testing.T) {
	h := newHarness(t, nil)
	h.stages[1].applyHook = func(context.Context, *StageContext) error {
		return NeedsOperator(errors.New("host unreachable"))
	}
	p, d := h.plan()
	_, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
	if !errors.Is(err, ErrNeedsOperator) {
		t.Fatalf("err = %v", err)
	}
	// The server disappeared while blocked; resume must recreate it.
	h.cloud.mu.Lock()
	delete(h.cloud.resources, "server")
	h.cloud.mu.Unlock()
	h.stages[1].applyHook = nil
	if _, err := h.engine.Resume(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)}); err != nil {
		t.Fatal(err)
	}
	if h.stages[0].applies != 2 {
		t.Fatalf("server applies = %d", h.stages[0].applies)
	}
}

func TestFailuresPreserveResourcesAndClassifyState(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		state     State
		class     error
		resumable bool
	}{
		{"needs operator", NeedsOperator(errors.New("tailnet authorization denied")), StateBlocked, ErrNeedsOperator, true},
		{"terminal", Terminal(errors.New("incompatible image")), StateFailedTerminal, ErrTerminal, false},
		{"unclassified", errors.New("boom"), StateFailedRecoverable, ErrRecoverable, true},
		{"transient exhausted", Transient(errors.New("rate limited")), StateFailedRecoverable, ErrRecoverable, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.stages[1].applyHook = func(context.Context, *StageContext) error { return tc.err }
			p, d := h.plan()
			_, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
			var report *FailureReport
			if !errors.As(err, &report) || !errors.Is(err, tc.class) {
				t.Fatalf("err = %v", err)
			}
			if report.State != tc.state || report.Stage != "daemon" || len(report.Completed) != 1 {
				t.Fatalf("report = %+v", report)
			}
			if len(report.Retained) != 1 || report.Retained[0].Name != "server" || !report.Retained[0].Created {
				t.Fatalf("retained = %+v", report.Retained)
			}
			if _, ok := h.cloud.lookup("server"); !ok {
				t.Fatal("failure deleted a created resource")
			}
			if r := h.status(p.RunID); r.State != tc.state {
				t.Fatalf("journaled state = %s", r.State)
			}
			var buf bytes.Buffer
			_ = RenderFailure(&buf, report)
			if !strings.Contains(buf.String(), "server/server 1 (created by this run)") {
				t.Fatalf("render failure:\n%s", buf.String())
			}
			h.stages[1].applyHook = nil
			_, err = h.engine.Resume(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
			if tc.resumable && err != nil {
				t.Fatalf("resume: %v", err)
			}
			if !tc.resumable && !errors.Is(err, ErrInvalidState) {
				t.Fatalf("resume of terminal run: %v", err)
			}
		})
	}
}

func TestBlockedPlanCannotBeApplied(t *testing.T) {
	h := newHarness(t, nil)
	h.stages[0].blocking = true
	p, d := h.plan()
	if _, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)}); !errors.Is(err, ErrPlanBlocked) {
		t.Fatalf("err = %v", err)
	}
	if h.cloud.creates != 0 {
		t.Fatal("blocked plan mutated provider state")
	}
}

func TestCancelPlannedRun(t *testing.T) {
	h := newHarness(t, nil)
	p, d := h.plan()
	if err := h.engine.Cancel(context.Background(), p.RunID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("apply cancelled run: %v", err)
	}
	if h.cloud.creates != 0 {
		t.Fatal("cancel mutated provider state")
	}
}

func TestSecretsNeverReachJournalOrErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	j, err := OpenFileJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, j)
	h.stages[0].applyHook = func(ctx context.Context, sc *StageContext) error {
		if _, err := sc.Secret(ctx, "undeclared"); !errors.Is(err, ErrUndeclaredSecret) {
			t.Errorf("undeclared secret: %v", err)
		}
		tok, err := sc.Secret(ctx, "api_token")
		if err != nil {
			return err
		}
		if fmt.Sprint(tok) != redacted {
			t.Errorf("secret printed as %q", fmt.Sprint(tok))
		}
		_ = sc.RecordOutput(ctx, "echo", "Bearer "+tok.Reveal())
		return NeedsOperator(fmt.Errorf("provider rejected token %s", tok.Reveal()))
	}
	p, d := h.plan()
	_, err = h.engine.Apply(context.Background(), ApplyRequest{RunID: p.RunID, Digest: string(d)})
	if err == nil || strings.Contains(err.Error(), fakeToken) || errors.Unwrap(err) != ErrNeedsOperator {
		t.Fatalf("err = %v", err)
	}
	data, rerr := os.ReadFile(filepath.Join(dir, p.RunID+".jsonl"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	if bytes.Contains(data, []byte(fakeToken)) {
		t.Fatal("journal contains secret value")
	}
	if !bytes.Contains(data, []byte(redacted)) || !bytes.Contains(data, []byte("MUNIBOT_EXAMPLE_TOKEN")) {
		t.Fatal("journal missing redaction marker or secret reference")
	}
}
