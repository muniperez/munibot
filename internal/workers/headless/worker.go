package headless

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	probeOutputLimit       = 64 << 10
	defaultTeardownTimeout = 2 * time.Second
)

// Worker is a workers.Worker for one headless CLI, transport and account.
type Worker struct {
	spec Spec
	log  *slog.Logger
	// sessionTimer bounds a session; nil uses context.WithTimeoutCause. Tests
	// replace it to fire the session timeout at a chosen moment.
	sessionTimer func(parent context.Context, d time.Duration, cause error) (context.Context, context.CancelFunc)
}

var _ workers.Worker = (*Worker)(nil)

// New validates spec and returns a Worker. It does not run the CLI.
func New(spec Spec) (*Worker, error) {
	bad := func(msg string) (*Worker, error) {
		return nil, &workers.Error{Kind: workers.ErrConfigurationInvalid, Provider: spec.Provider, Transport: spec.Transport, Diagnostic: msg}
	}
	switch {
	case spec.Provider == "" || spec.Transport == "" || spec.Transport == workers.ACP:
		return bad("headless worker requires a provider and a named headless transport")
	case !filepath.IsAbs(spec.Executable):
		return bad("headless worker requires a pinned absolute executable path")
	case spec.BuildCommand == nil:
		return bad("headless worker requires a command builder")
	case len(spec.ProbeArgs) == 0 || spec.ParseProbe == nil || spec.AcceptVersion == nil:
		return bad("headless worker requires explicit probe, authentication and version verification hooks")
	case spec.SupportsResume && len(spec.SessionIDKey) < 32:
		return bad("resumable headless worker requires a session ID key of at least 32 bytes")
	}
	if spec.Launcher == nil {
		spec.Launcher = workers.LocalLauncher{}
	}
	if spec.NewParser == nil {
		spec.NewParser = func() Parser { return NewJSONLParser(NeutralMapper) }
	}
	if spec.Classify == nil {
		spec.Classify = DefaultClassify
	}
	if spec.TeardownTimeout <= 0 {
		spec.TeardownTimeout = defaultTeardownTimeout
	}
	log := spec.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Worker{spec: spec, log: log.With("provider", spec.Provider, "transport", spec.Transport)}, nil
}

func (w *Worker) ID() workers.ProviderID { return w.spec.Provider }

func (w *Worker) fail(kind workers.ErrorKind, diagnostic string, cause error) *workers.Error {
	return &workers.Error{Kind: kind, Provider: w.spec.Provider, Transport: w.spec.Transport, Diagnostic: diagnostic, Cause: cause}
}

// stamp fills provider metadata on an error produced by a hook.
func (w *Worker) stamp(e *workers.Error) *workers.Error {
	if e.Provider == "" {
		e.Provider = w.spec.Provider
	}
	if e.Transport == "" {
		e.Transport = w.spec.Transport
	}
	return e
}

// asError converts any hook error into a stamped *workers.Error.
func (w *Worker) asError(err error, kind workers.ErrorKind, diagnostic string) *workers.Error {
	var we *workers.Error
	if errors.As(err, &we) {
		cp := *we
		return w.stamp(&cp)
	}
	return w.fail(kind, diagnostic, err)
}

// probe runs the version/status command and enforces the verified version.
func (w *Worker) probe(ctx context.Context, dir string, env []string) (ProbeResult, error) {
	if len(w.spec.ProbeArgs) == 0 {
		return ProbeResult{}, w.fail(workers.ErrConfigurationInvalid, "headless worker has no probe command", nil)
	}
	proc, err := w.spec.Launcher.Start(ctx, workers.LaunchRequest{
		Executable: w.spec.Executable, Args: w.spec.ProbeArgs, WorkingDir: dir, EnvAllowlist: env,
	})
	if err != nil {
		return ProbeResult{}, w.probeFailure(ctx, err)
	}
	_ = proc.Stdin().Close()
	var stdout, stderr boundedBuffer
	stdout.limit, stderr.limit = probeOutputLimit, probeOutputLimit
	var wg sync.WaitGroup
	ioDone := make(chan struct{})
	for _, c := range []struct {
		r io.Reader
		w io.Writer
	}{{proc.Stdout(), &stdout}, {proc.Stderr(), &stderr}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(c.w, c.r)
		}()
	}
	go func() { wg.Wait(); close(ioDone) }()
	if !w.awaitIO(ctx, ioDone, proc) {
		return ProbeResult{}, w.fail(workers.ErrProviderUnavailable, "CLI probe did not release its output", nil)
	}
	waitErr := proc.Wait()
	if ctx.Err() != nil {
		return ProbeResult{}, w.probeFailure(ctx, ctx.Err())
	}
	res, err := w.spec.ParseProbe(ProbeOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Err: waitErr})
	if err != nil {
		return ProbeResult{}, w.asError(err, workers.ErrProviderUnavailable, "CLI probe could not be interpreted")
	}
	if !w.spec.AcceptVersion(res.CLIVersion) {
		return ProbeResult{}, w.fail(workers.ErrTransportUnavailable, "installed CLI version is not verified for this transport", nil)
	}
	return res, nil
}

// awaitIO waits for the process output to close. If ctx ends first the process
// is killed; if a surviving descendant still holds the pipes after the teardown
// timeout, the readers are closed. It reports whether output closed on its own.
func (w *Worker) awaitIO(ctx context.Context, done <-chan struct{}, proc workers.Process) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		_ = proc.Kill()
	}
	t := time.NewTimer(w.spec.TeardownTimeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		_ = proc.Stdout().Close()
		_ = proc.Stderr().Close()
		<-done
		return false
	}
}

func (w *Worker) probeFailure(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return w.fail(workers.ErrStartupTimeout, "CLI probe timed out", err)
	}
	if ctx.Err() != nil {
		return w.fail(workers.ErrCancelled, "CLI probe cancelled", err)
	}
	return w.asError(err, workers.ErrProviderUnavailable, "CLI probe could not run")
}

func (w *Worker) Capabilities(ctx context.Context) (workers.Capabilities, error) {
	dir := w.spec.ProbeDir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return workers.Capabilities{}, w.fail(workers.ErrInternalAdapter, "resolve probe directory", err)
		}
		dir = wd
	}
	res, err := w.probe(ctx, dir, w.spec.EnvAllowlist)
	if err != nil {
		return workers.Capabilities{}, w.outbound(err)
	}
	s := w.spec
	rt := workers.Runtime{CLIVersion: res.CLIVersion, AdapterVersion: s.AdapterVersion}
	resume := workers.Unsupported
	if s.SupportsResume {
		resume = workers.Supported
	}
	mediation := workers.Unsupported
	if s.Mediation != nil {
		mediation = workers.Supported
	}
	features := map[workers.Feature]workers.Support{
		workers.FeatureStreaming:          workers.Supported,
		workers.FeatureCancellation:       workers.Supported,
		workers.FeatureResume:             resume,
		workers.FeaturePermissionRequests: mediation,
		workers.FeaturePermissionPause:    mediation,
	}
	for k, v := range s.Features {
		features[k] = v
	}
	events := map[workers.EventKind]workers.Support{
		workers.EventSessionStarted:  workers.Supported,
		workers.EventSessionFinished: workers.Supported,
		workers.EventSessionResumed:  resume,
	}
	for k, v := range s.Events {
		events[k] = v
	}
	return workers.Capabilities{
		Runtime:            rt,
		Verification:       workers.Verification{At: s.VerifiedAt, Runtime: rt, TestedRange: s.TestedRange},
		CredentialRef:      s.CredentialRef,
		Authentication:     res.Authentication,
		Transports:         map[workers.Transport]workers.Support{s.Transport: workers.Supported},
		Models:             res.Models,
		Features:           features,
		Events:             events,
		CancellationBound:  s.CancellationBound,
		ResumeRequirements: s.ResumeNote,
		UsageSignals:       s.UsageSignals,
		QuotaSignals:       s.QuotaSignals,
		RateLimitSignals:   s.RateLimitSignals,
		ControlLimits:      s.ControlLimits,
	}, nil
}

func (w *Worker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	return w.open(ctx, req, nil)
}

// open runs launch and sanitizes any error at the outbound boundary.
func (w *Worker) open(ctx context.Context, req workers.StartRequest, ref *workers.SessionReference) (workers.Session, error) {
	s, err := w.launch(ctx, req, ref)
	if err != nil {
		return nil, w.outbound(err)
	}
	return s, nil
}

func (w *Worker) Resume(ctx context.Context, req workers.ResumeRequest) (workers.Session, error) {
	if !w.spec.SupportsResume {
		return nil, w.fail(workers.ErrResumeUnsupported, "CLI cannot restore sessions", nil)
	}
	ref := req.Reference
	if _, ok := w.openSessionID(ref.ID); !ok {
		return nil, w.outbound(w.fail(workers.ErrResumeExpired, "session reference is not restorable by this adapter", nil))
	}
	return w.open(ctx, req.StartRequest, &ref)
}

// checkReference verifies the saved reference against the new request and the
// probed runtime. Any mismatch means the conversation cannot be trusted.
func (w *Worker) checkReference(req workers.StartRequest, ref workers.SessionReference, version string) error {
	match := ref.Provider == req.Provider && ref.Transport == req.Transport &&
		ref.WorkspaceID == req.WorkspaceID && ref.TaskID == req.TaskID &&
		ref.WorkingDir == req.WorkingDir && ref.CredentialRef == req.CredentialRef &&
		ref.Model == req.Model && ref.RepositoryRevision == req.RepositoryRevision &&
		(ref.CLIVersion == "" || ref.CLIVersion == version)
	if !match {
		return w.fail(workers.ErrResumeExpired, "session reference does not match the account, workspace, revision or runtime", nil)
	}
	return nil
}

func (w *Worker) launch(ctx context.Context, req workers.StartRequest, ref *workers.SessionReference) (workers.Session, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	switch {
	case req.Provider != w.spec.Provider || req.Transport != w.spec.Transport:
		return nil, w.fail(workers.ErrConfigurationInvalid, "request does not match the configured provider and transport", nil)
	case req.CredentialRef != w.spec.CredentialRef:
		return nil, w.fail(workers.ErrConfigurationInvalid, "request does not match the configured account", nil)
	case req.Policy.RequirePermissionMediation && w.spec.Mediation == nil:
		return nil, w.fail(workers.ErrCapabilityUnsupported, "headless CLI cannot mediate permissions", nil)
	}
	lim := req.Limits
	if !lim.Deadline.IsZero() && !lim.Deadline.After(time.Now()) {
		return nil, w.fail(workers.ErrStartupTimeout, "deadline passed before startup", nil)
	}

	// Startup (probe and first output) is bounded by the startup timeout and
	// the deadline, but not by the session timeout, which starts with the process.
	pctx, pcancel := ctx, context.CancelFunc(func() {})
	if !lim.Deadline.IsZero() {
		pctx, pcancel = context.WithDeadline(pctx, lim.Deadline)
	}
	probeCtx, probeCancel := pctx, func() {}
	if lim.StartupTimeout > 0 {
		probeCtx, probeCancel = context.WithTimeout(pctx, lim.StartupTimeout)
	}
	res, err := w.probe(probeCtx, req.WorkingDir, req.EnvAllowlist)
	probeCancel()
	pcancel()
	if err == nil && res.Authentication != workers.Supported {
		err = w.fail(workers.ErrAuthenticationRequired, "CLI account is not verified as authenticated", nil)
	}
	if err == nil && ref != nil {
		err = w.checkReference(req, *ref, res.CLIVersion)
	}
	var cmd Command
	var nativeRef *workers.SessionReference
	if err == nil {
		if ref != nil {
			cp := *ref
			id, _ := w.openSessionID(ref.ID)
			cp.ID = workers.SessionID(id)
			nativeRef = &cp
		}
		cmd, err = w.spec.BuildCommand(CommandRequest{StartRequest: req, Resume: nativeRef})
		if err != nil {
			err = w.asError(err, workers.ErrConfigurationInvalid, "command could not be built")
		}
	}
	if err != nil {
		return nil, err
	}

	sctx, cancel := context.WithCancelCause(ctx)
	closeCtx := func() { cancel(errClosed) }
	if lim.SessionTimeout > 0 {
		var c context.CancelFunc
		timer := w.sessionTimer
		if timer == nil {
			timer = context.WithTimeoutCause
		}
		sctx, c = timer(sctx, lim.SessionTimeout, errSessionDeadline)
		prev := closeCtx
		closeCtx = func() { c(); prev() }
	}
	if !lim.Deadline.IsZero() {
		var c context.CancelFunc
		sctx, c = context.WithDeadlineCause(sctx, lim.Deadline, errSessionDeadline)
		prev := closeCtx
		closeCtx = func() { c(); prev() }
	}

	proc, err := w.spec.Launcher.Start(sctx, workers.LaunchRequest{
		Executable: w.spec.Executable, Args: cmd.Args, WorkingDir: req.WorkingDir, EnvAllowlist: req.EnvAllowlist,
	})
	if err != nil {
		closeCtx()
		return nil, w.asError(err, workers.ErrSessionFailed, "CLI could not be launched")
	}

	s := newSession(w, req, ref, nativeRef, sctx, cancel, closeCtx, proc, cmd)
	go s.run()
	select {
	case err := <-s.started:
		if err != nil {
			<-s.done
			return nil, err
		}
		return s, nil
	case <-ctx.Done():
		// Close unblocks any event send, then reports startup state.
		_ = s.Close()
		if err := <-s.started; err != nil {
			return nil, err
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, w.fail(workers.ErrStartupTimeout, "startup timed out", ctx.Err())
		}
		return nil, w.fail(workers.ErrCancelled, "startup cancelled", ctx.Err())
	}
}

func newSessionID() workers.SessionID {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return workers.SessionID("hl-" + hex.EncodeToString(b[:]))
}

// boundedBuffer keeps the first limit bytes written and discards the rest.
type boundedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}
