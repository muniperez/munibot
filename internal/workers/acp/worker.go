package acp

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

const maxIdentifierBytes = 256

// Worker runs one configured provider and account over ACP. It performs no
// fallback: every failure is returned as a typed error.
type Worker struct {
	cfg Config
	ids sessionIDs
}

var _ workers.Worker = (*Worker)(nil)

// New validates the configuration. No CLI is started until Capabilities,
// Start or Resume is called.
func New(cfg Config) (*Worker, error) {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Worker{cfg: cfg, ids: newSessionIDs(cfg.SessionIDKey)}, nil
}

func (w *Worker) ID() workers.ProviderID { return w.cfg.Provider }

// handshake is the verified result of launching the CLI and running ACP
// initialize plus the provider probe.
type handshake struct {
	conn     *conn
	caps     workers.Capabilities
	resume   bool
	load     bool
	verified bool
	// account is the probe's authentication verdict for the configured
	// account: Supported only on positive confirmation.
	account workers.Support
	// session is the session the probe created with ProbeInput.NewSession.
	session acpsdk.SessionId
}

// Capabilities launches the CLI, runs ACP initialize and the provider probe,
// then stops the process. The handshake is never cached, so an upgraded CLI is
// re-verified on every call; only a provider's positive sign-in result may be
// reused through Config.AuthCache.
func (w *Worker) Capabilities(ctx context.Context) (workers.Capabilities, error) {
	if err := ctx.Err(); err != nil {
		return workers.Capabilities{}, w.failure(workers.ErrCancelled, "capability probe cancelled", err)
	}
	procCtx, cancel := context.WithCancel(ctx)
	startup, stop := context.WithTimeout(procCtx, w.cfg.StartupTimeout)
	defer stop()
	h, err := w.handshake(ctx, startup, procCtx, cancel, w.cfg.ProbeDir, w.cfg.Args, w.cfg.EnvAllowlist)
	if err != nil {
		return workers.Capabilities{}, err
	}
	h.conn.shutdown(w.cfg.CancelGrace)
	return h.caps, nil
}

func (w *Worker) handshake(parent, startup, procCtx context.Context, cancel context.CancelFunc, dir string, args, env []string) (*handshake, error) {
	c, err := w.dial(procCtx, cancel, dir, args, env)
	if err != nil {
		return nil, err
	}
	fail := func(e *workers.Error) (*handshake, error) {
		c.shutdown(0)
		return nil, e
	}
	resp, err := c.sdk.Initialize(startup, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientInfo:      &acpsdk.Implementation{Name: "munibot", Version: AdapterVersion},
	})
	if err != nil {
		return fail(w.classifyStartup(err, parent, startup, c, "ACP initialize failed"))
	}
	info := InitializeInfo{ProtocolVersion: int(resp.ProtocolVersion), AuthMethods: len(resp.AuthMethods)}
	if resp.AgentInfo != nil {
		info.AgentName = identifier(resp.AgentInfo.Name)
		info.AgentVersion = identifier(resp.AgentInfo.Version)
	}
	var opened acpsdk.SessionId
	newSession := func(ctx context.Context) error {
		if opened != "" {
			return nil
		}
		resp, err := c.sdk.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: dir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			return err
		}
		if identifier(string(resp.SessionId)) != string(resp.SessionId) || resp.SessionId == "" {
			return w.failure(workers.ErrOutputProtocolInvalid, "agent returned an invalid session ID", nil)
		}
		opened = resp.SessionId
		return nil
	}
	probe, err := w.cfg.Probe(startup, ProbeInput{Initialize: info, CredentialRef: w.cfg.CredentialRef, WorkingDir: dir, NewSession: newSession, Process: c.proc})
	if err != nil {
		return fail(w.classifyStartup(err, parent, startup, nil, "provider readiness probe failed"))
	}
	session := resp.AgentCapabilities.SessionCapabilities
	h := &handshake{conn: c, resume: session.Resume != nil, load: resp.AgentCapabilities.LoadSession, session: opened}
	h.account = w.account(probe)
	h.caps, h.verified = w.capabilities(info, probe, h.account, w.ids.resumable() && (h.resume || h.load))
	return h, nil
}

// account fails closed: authentication counts only when the probe positively
// confirms the configured account. A confirmed different account is
// Unsupported; anything else is Unknown.
func (w *Worker) account(p ProbeResult) workers.Support {
	switch {
	case p.Authentication == workers.Supported && p.CredentialRef == w.cfg.CredentialRef && p.CredentialRef != "":
		return workers.Supported
	case p.Authentication == workers.Supported, p.Authentication == workers.Unsupported:
		return workers.Unsupported
	}
	return workers.Unknown
}

func (w *Worker) capabilities(info InitializeInfo, probe ProbeResult, auth workers.Support, resumable bool) (workers.Capabilities, bool) {
	version := identifier(probe.CLIVersion)
	if version == "" {
		version = info.AgentVersion
	}
	runtime := workers.Runtime{CLIVersion: version, AdapterVersion: AdapterVersion, SDKVersion: SDKVersion}
	v := w.cfg.Verification
	transport := workers.Unknown
	verified := false
	switch {
	case info.ProtocolVersion != acpsdk.ProtocolVersionNumber:
		transport = workers.Unsupported
	case version != "" && slices.Contains(v.CLIVersions, version) && !v.At.IsZero() && v.TestedRange != "":
		transport, verified = workers.Supported, true
	}
	resume := workers.Unsupported
	if resumable {
		resume = workers.Supported
	}
	features := map[workers.Feature]workers.Support{
		// ACP streams session/update notifications and blocks each tool call
		// on session/request_permission until the client answers.
		workers.FeatureStreaming:          workers.Supported,
		workers.FeaturePermissionRequests: workers.Supported,
		workers.FeaturePermissionPause:    workers.Supported,
		workers.FeatureCancellation:       workers.Supported,
		workers.FeatureResume:             resume,
	}
	for feature, state := range w.cfg.Features {
		if feature == workers.FeatureResume && !resumable {
			continue
		}
		features[feature] = state
	}
	caps := workers.Capabilities{
		Runtime:        runtime,
		CredentialRef:  w.cfg.CredentialRef,
		Authentication: auth,
		Transports:     map[workers.Transport]workers.Support{workers.ACP: transport},
		Models:         cloneModels(w.cfg.Models),
		Features:       features,
		Events: map[workers.EventKind]workers.Support{
			workers.EventSessionStarted:      workers.Supported,
			workers.EventSessionResumed:      resume,
			workers.EventSessionFinished:     workers.Supported,
			workers.EventAssistantMessage:    workers.Supported,
			workers.EventProgress:            workers.Supported,
			workers.EventToolActivity:        workers.Supported,
			workers.EventPermissionRequested: workers.Supported,
			workers.EventUsage:               features[workers.FeatureUsage],
			workers.EventQuota:               features[workers.FeatureQuota],
			workers.EventRateLimited:         features[workers.FeatureRateLimit],
		},
		CancellationBound: 2 * w.cfg.CancelGrace,
		UsageSignals:      slices.Clone(w.cfg.UsageSignals),
		QuotaSignals:      slices.Clone(w.cfg.QuotaSignals),
		RateLimitSignals:  slices.Clone(w.cfg.RateLimitSignals),
		ControlLimits:     w.cfg.ControlLimits,
	}
	if resumable {
		caps.ResumeRequirements = "same provider account, CLI version, workspace, task, worktree, revision and model; the agent must still hold the session"
	}
	if verified {
		caps.Verification = workers.Verification{At: v.At, Runtime: runtime, TestedRange: v.TestedRange}
	}
	return caps, verified
}

// Start launches the CLI, verifies it, creates an ACP session and sends the
// prompt. It returns after session/new succeeds or with a typed error.
func (w *Worker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	return w.open(ctx, req, nil)
}

// Resume continues the exact ACP session in Reference through session/resume
// (or session/load, discarding the replayed history). It never creates a
// replacement session.
func (w *Worker) Resume(ctx context.Context, req workers.ResumeRequest) (workers.Session, error) {
	if !w.ids.resumable() || w.cfg.Features[workers.FeatureResume] == workers.Unsupported {
		return nil, w.failure(workers.ErrResumeUnsupported, "resume is not verified for this provider", nil)
	}
	ref := req.Reference
	return w.open(ctx, req.StartRequest, &ref)
}

func (w *Worker) checkRequest(ctx context.Context, req workers.StartRequest) error {
	if err := ctx.Err(); err != nil {
		return w.failure(workers.ErrCancelled, "startup cancelled", err)
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if req.Provider != w.cfg.Provider || req.Transport != workers.ACP || req.CredentialRef != w.cfg.CredentialRef {
		return w.failure(workers.ErrConfigurationInvalid, "request does not match the configured provider, ACP transport or account", nil)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return w.failure(workers.ErrConfigurationInvalid, "ACP session requires a prompt", nil)
	}
	if req.Model != "" && !slices.ContainsFunc(w.cfg.Models, func(m workers.ModelCapability) bool { return m.ID == req.Model }) {
		return w.failure(workers.ErrCapabilityUnsupported, "requested model is not a verified canonical model", nil)
	}
	for _, name := range req.EnvAllowlist {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return w.failure(workers.ErrConfigurationInvalid, "environment allowlist must contain variable names", nil)
		}
	}
	if !req.Limits.Deadline.IsZero() && !req.Limits.Deadline.After(w.cfg.Now()) {
		return w.failure(workers.ErrStartupTimeout, "attempt deadline elapsed before startup", context.DeadlineExceeded)
	}
	return nil
}

func (w *Worker) open(ctx context.Context, req workers.StartRequest, ref *workers.SessionReference) (workers.Session, error) {
	if err := w.checkRequest(ctx, req); err != nil {
		return nil, err
	}
	args := slices.Clone(w.cfg.Args)
	if w.cfg.RequestArgs != nil {
		extra, err := w.cfg.RequestArgs(req)
		if err != nil {
			return nil, w.classify(err, nil, "provider request arguments rejected")
		}
		args = append(args, extra...)
	}
	env := slices.Clone(w.cfg.EnvAllowlist)
	for _, name := range req.EnvAllowlist {
		if !slices.Contains(env, name) {
			env = append(env, name)
		}
	}

	now := w.cfg.Now()
	timeout := w.cfg.StartupTimeout
	if t := req.Limits.StartupTimeout; t > 0 && t < timeout {
		timeout = t
	}
	if d := req.Limits.Deadline; !d.IsZero() && d.Sub(now) < timeout {
		timeout = d.Sub(now)
	}
	procCtx, cancel := context.WithCancel(ctx)
	startup, stop := context.WithTimeout(procCtx, timeout)
	defer stop()

	h, err := w.handshake(ctx, startup, procCtx, cancel, req.WorkingDir, args, env)
	if err != nil {
		return nil, err
	}
	c := h.conn
	fail := func(e *workers.Error) (workers.Session, error) {
		c.shutdown(0)
		return nil, e
	}
	switch {
	case !h.verified:
		return fail(w.failure(workers.ErrTransportUnavailable, "ACP is not verified for the installed CLI version", nil))
	case h.account == workers.Unknown:
		return fail(w.failure(workers.ErrAuthenticationRequired, "the configured provider account is not confirmed as signed in", nil))
	case h.account != workers.Supported:
		return fail(w.failure(workers.ErrAuthenticationRejected, "the CLI is not signed in to the configured provider account", nil))
	case req.Policy.RequirePermissionMediation &&
		(h.caps.Features[workers.FeaturePermissionRequests] != workers.Supported || h.caps.Features[workers.FeaturePermissionPause] != workers.Supported):
		return fail(w.failure(workers.ErrCapabilityUnsupported, "policy requires verified permission visibility and pause", nil))
	case ref != nil && h.caps.Features[workers.FeatureResume] != workers.Supported:
		return fail(w.failure(workers.ErrResumeUnsupported, "agent does not support session resume", nil))
	}
	var native acpsdk.SessionId
	if ref != nil {
		var ok bool
		if native, ok = w.ids.open(ref.ID); !ok || !matches(*ref, req, h.caps.Runtime.CLIVersion) {
			return fail(w.failure(workers.ErrResumeExpired, "session reference does not match the request or installed runtime", nil))
		}
	}

	s := newSession(w, c, req, ctx)
	if ref == nil && h.session != "" {
		// The probe already created this launch's session.
		native = h.session
		c.client.bind(s, native, false)
	} else if ref == nil {
		resp, err := c.sdk.NewSession(startup, acpsdk.NewSessionRequest{Cwd: req.WorkingDir, McpServers: []acpsdk.McpServer{}})
		if err != nil {
			return fail(w.classifyStartup(err, ctx, startup, c, "ACP session/new failed"))
		}
		if native = resp.SessionId; identifier(string(native)) != string(native) || native == "" {
			return fail(w.failure(workers.ErrOutputProtocolInvalid, "agent returned an invalid session ID", nil))
		}
		c.client.bind(s, native, false)
	} else {
		if err := w.restore(startup, c, h, s, native, req.WorkingDir); err != nil {
			e := w.classifyStartup(err, ctx, startup, c, "ACP session resume failed")
			switch e.Kind {
			case workers.ErrSessionFailed, workers.ErrCapabilityUnsupported, workers.ErrInternalAdapter:
				if !c.disconnected() {
					e.Kind, e.Retryable, e.Diagnostic = workers.ErrResumeExpired, false, "agent could not restore the session"
				}
			}
			return fail(e)
		}
	}
	if w.cfg.ConfigureSession != nil {
		if err := w.cfg.ConfigureSession(startup, c.sdk, native, req); err != nil {
			return fail(w.classifyStartup(err, ctx, startup, c, "provider session configuration failed"))
		}
	}
	first, seq := workers.EventSessionStarted, uint64(0)
	if ref != nil {
		first, seq = workers.EventSessionResumed, ref.LastSequence
	}
	s.begin(native, w.ids.seal(native), seq, first, prompt(req))
	return s, nil
}

func (w *Worker) restore(ctx context.Context, c *conn, h *handshake, s *session, id acpsdk.SessionId, cwd string) error {
	if h.resume {
		c.client.bind(s, id, false)
		_, err := c.sdk.ResumeSession(ctx, acpsdk.ResumeSessionRequest{SessionId: id, Cwd: cwd})
		return err
	}
	// session/load replays history as session/update notifications; the
	// previous attempt already reported it, so suppress the replay.
	c.client.bind(s, id, true)
	_, err := c.sdk.LoadSession(ctx, acpsdk.LoadSessionRequest{SessionId: id, Cwd: cwd, McpServers: []acpsdk.McpServer{}})
	c.client.setReplaying(false)
	return err
}

func matches(ref workers.SessionReference, req workers.StartRequest, cliVersion string) bool {
	return ref.Provider == req.Provider && ref.Transport == req.Transport && ref.CredentialRef == req.CredentialRef &&
		ref.WorkspaceID == req.WorkspaceID && ref.TaskID == req.TaskID && ref.WorkingDir == req.WorkingDir &&
		ref.RepositoryRevision == req.RepositoryRevision && ref.Model == req.Model &&
		ref.AttemptID != "" && ref.AttemptID != req.AttemptID && ref.CLIVersion == cliVersion
}

func prompt(req workers.StartRequest) string {
	if len(req.AcceptanceCriteria) == 0 {
		return req.Prompt
	}
	var b strings.Builder
	b.WriteString(req.Prompt)
	b.WriteString("\n\nAcceptance criteria:\n")
	for _, c := range req.AcceptanceCriteria {
		b.WriteString("- ")
		b.WriteString(c)
		b.WriteString("\n")
	}
	return b.String()
}

// identifier returns s when it is a bounded single-line printable token, or
// "" otherwise. Provider-supplied IDs and versions are untrusted.
func identifier(s string) string {
	if len(s) > maxIdentifierBytes {
		return ""
	}
	for _, r := range s {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return ""
		}
	}
	return s
}

func deadline(req workers.StartRequest, now time.Time) time.Time {
	d := req.Limits.Deadline
	if t := req.Limits.SessionTimeout; t > 0 {
		if end := now.Add(t); d.IsZero() || end.Before(d) {
			d = end
		}
	}
	return d
}
