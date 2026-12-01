// Package fake provides an in-memory scripted worker for orchestrator and
// adapter contract tests. It never starts processes or contacts providers.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	Provider workers.ProviderID = "fake"
	Headless workers.Transport  = "script"
)

// Options is copied by New. StartupError, if set, is returned before a
// session exists. Script is replayed per attempt and may contain a final
// SessionFinished event; otherwise the fake supplies a successful terminal.
type Options struct {
	Provider     workers.ProviderID
	Transport    workers.Transport
	Capabilities *workers.Capabilities
	StartupError *workers.Error
	Script       []workers.Event
}

type Worker struct {
	id           workers.ProviderID
	transport    workers.Transport
	caps         workers.Capabilities
	startupError *workers.Error
	script       []byte
	scriptErr    error

	mu       sync.Mutex
	sessions map[workers.SessionID]record
}

var nextID atomic.Uint64

type record struct {
	ref   workers.SessionReference
	scope []string
}

var _ workers.Worker = (*Worker)(nil)

func New(opt Options) *Worker {
	if opt.Provider == "" {
		opt.Provider = Provider
	}
	if opt.Transport == "" {
		opt.Transport = Headless
	}
	caps := DefaultCapabilities(opt.Transport)
	if opt.Capabilities != nil {
		caps = copyCapabilities(*opt.Capabilities)
	}
	w := &Worker{id: opt.Provider, transport: opt.Transport, caps: caps, sessions: make(map[workers.SessionID]record)}
	if opt.StartupError != nil {
		copy := *opt.StartupError
		w.startupError = &copy
	}
	// Copy nested fixture data so each worker can be shared across tests
	// without retaining caller-owned payloads. Runtime causes are not events.
	w.script, w.scriptErr = json.Marshal(opt.Script)
	return w
}

func DefaultCapabilities(transport workers.Transport) workers.Capabilities {
	runtime := workers.Runtime{CLIVersion: "fake-v1", AdapterVersion: "fake-v1"}
	if transport == workers.ACP {
		runtime.SDKVersion = "fake-acp-v1"
	}
	return workers.Capabilities{
		Runtime: runtime,
		Verification: workers.Verification{
			At: time.Unix(1, 0).UTC(), Runtime: runtime, TestedRange: runtime.CLIVersion,
		},
		Authentication: workers.Supported,
		Transports:     map[workers.Transport]workers.Support{transport: workers.Supported},
		Models:         []workers.ModelCapability{{ID: "test-model", Authoritative: true}},
		Features: map[workers.Feature]workers.Support{
			workers.FeatureStreaming:          workers.Supported,
			workers.FeaturePermissionRequests: workers.Supported,
			workers.FeaturePermissionPause:    workers.Supported,
			workers.FeatureCancellation:       workers.Supported,
			workers.FeatureResume:             workers.Supported,
			workers.FeatureUsage:              workers.Supported,
			workers.FeatureQuota:              workers.Supported,
			workers.FeatureRateLimit:          workers.Supported,
			workers.FeatureSandboxControls:    workers.Unsupported,
		},
		CancellationBound:  time.Second,
		ResumeRequirements: "same worker instance and matching completed attempt",
	}
}

func (w *Worker) ID() workers.ProviderID { return w.id }

func (w *Worker) Capabilities(ctx context.Context) (workers.Capabilities, error) {
	if err := ctx.Err(); err != nil {
		return workers.Capabilities{}, w.failure(workers.ErrCancelled, "capability probe cancelled", err)
	}
	return copyCapabilities(w.caps), nil
}

func (w *Worker) Start(ctx context.Context, req workers.StartRequest) (workers.Session, error) {
	if err := w.checkStart(ctx, req); err != nil {
		return nil, err
	}
	id := workers.SessionID(fmt.Sprintf("fake-%d", nextID.Add(1)))
	return w.run(ctx, req, id, 0, workers.EventSessionStarted), nil
}

func (w *Worker) Resume(ctx context.Context, req workers.ResumeRequest) (workers.Session, error) {
	if w.caps.Features[workers.FeatureResume] != workers.Supported {
		return nil, w.failure(workers.ErrResumeUnsupported, "resume is not verified", nil)
	}
	if err := w.checkStart(ctx, req.StartRequest); err != nil {
		return nil, err
	}
	ref := req.Reference
	w.mu.Lock()
	prior, ok := w.sessions[ref.ID]
	if !ok || prior.ref != ref || ref.WorkspaceID != req.WorkspaceID || ref.TaskID != req.TaskID ||
		ref.AttemptID == req.AttemptID || ref.WorkingDir != req.WorkingDir || ref.RepositoryRevision != req.RepositoryRevision ||
		ref.CredentialRef != req.CredentialRef || ref.Provider != req.Provider || ref.Transport != req.Transport ||
		ref.Model != req.Model || !slices.Equal(prior.scope, req.RepositoryScope) {
		w.mu.Unlock()
		return nil, w.failure(workers.ErrResumeExpired, "no matching resumable session reference", nil)
	}
	delete(w.sessions, ref.ID)
	w.mu.Unlock()
	return w.run(ctx, req.StartRequest, ref.ID, ref.LastSequence, workers.EventSessionResumed), nil
}

func (w *Worker) failure(kind workers.ErrorKind, diagnostic string, cause error) *workers.Error {
	return &workers.Error{Kind: kind, Provider: w.id, Transport: w.transport, Diagnostic: diagnostic, Cause: cause}
}

func (w *Worker) checkStart(ctx context.Context, req workers.StartRequest) error {
	if err := ctx.Err(); err != nil {
		return w.failure(workers.ErrCancelled, "startup cancelled", err)
	}
	if err := req.Validate(); err != nil {
		return err
	}
	if !req.Limits.Deadline.IsZero() && !req.Limits.Deadline.After(time.Now()) {
		return w.failure(workers.ErrStartupTimeout, "startup deadline elapsed", context.DeadlineExceeded)
	}
	if req.Provider != w.id || req.Transport != w.transport || req.CredentialRef != w.caps.CredentialRef {
		return w.failure(workers.ErrConfigurationInvalid, "request does not match the fake provider, transport or account", nil)
	}
	if w.startupError != nil {
		copy := *w.startupError
		copy.Provider, copy.Transport = w.id, w.transport
		return &copy
	}
	if w.caps.Authentication != workers.Supported {
		return w.failure(workers.ErrAuthenticationRequired, "fake account is not signed in", nil)
	}
	if w.caps.Transports[w.transport] != workers.Supported {
		return w.failure(workers.ErrTransportUnavailable, "fake transport is not supported", nil)
	}
	if req.Policy.RequirePermissionMediation &&
		(w.caps.Features[workers.FeaturePermissionRequests] != workers.Supported || w.caps.Features[workers.FeaturePermissionPause] != workers.Supported) {
		return w.failure(workers.ErrCapabilityUnsupported, "fake cannot mediate permissions", nil)
	}
	if w.scriptErr != nil {
		return w.failure(workers.ErrOutputProtocolInvalid, "fake script could not be decoded", w.scriptErr)
	}
	return nil
}

func copyCapabilities(c workers.Capabilities) workers.Capabilities {
	c.Transports = maps.Clone(c.Transports)
	c.Features = maps.Clone(c.Features)
	c.Events = maps.Clone(c.Events)
	c.Models = slices.Clone(c.Models)
	for i := range c.Models {
		c.Models[i].Aliases = slices.Clone(c.Models[i].Aliases)
	}
	c.UsageSignals = slices.Clone(c.UsageSignals)
	c.QuotaSignals = slices.Clone(c.QuotaSignals)
	c.RateLimitSignals = slices.Clone(c.RateLimitSignals)
	return c
}
