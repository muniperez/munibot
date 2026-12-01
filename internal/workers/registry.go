package workers

import (
	"context"
	"errors"
	"slices"
	"strings"
)

type Registration struct {
	Transport Transport
	Worker    Worker
}

type route struct {
	provider  ProviderID
	transport Transport
}

// Registry is immutable after construction. Registration never implies
// verification; Select checks the live runtime and account every time.
type Registry struct {
	workers   map[route]Worker
	providers map[ProviderID]bool
}

func NewRegistry(registrations ...Registration) (*Registry, error) {
	r := &Registry{workers: make(map[route]Worker), providers: make(map[ProviderID]bool)}
	for _, reg := range registrations {
		if reg.Worker == nil || !validName(string(reg.Transport)) {
			return nil, &Error{Kind: ErrConfigurationInvalid, Diagnostic: "registration needs a worker and a named transport"}
		}
		id := reg.Worker.ID()
		if !validName(string(id)) {
			return nil, &Error{Kind: ErrConfigurationInvalid, Diagnostic: "registration needs a named provider"}
		}
		key := route{id, reg.Transport}
		if r.workers[key] != nil {
			return nil, &Error{Kind: ErrConfigurationInvalid, Provider: id, Transport: reg.Transport, Diagnostic: "duplicate worker registration"}
		}
		r.workers[key], r.providers[id] = reg.Worker, true
	}
	return r, nil
}

func validName(s string) bool { return s != "" && strings.TrimSpace(s) == s }

// SelectionRequest supplies the already-authorized workspace configuration.
// Headless names the only permitted non-ACP mode. UncoveredModels is an
// explicit operator assertion that a model has no native route; it is only
// considered when Provider is empty and never replaces an explicit choice.
type SelectionRequest struct {
	Provider        ProviderID
	Model           string
	Headless        Transport
	CredentialRef   CredentialRef
	Policy          PolicyContext
	Required        []Feature
	UncoveredModels map[string]bool
}

// Selection records a decision for an attempt. Start the selected Worker
// directly; a Start or session failure is not grounds to call Select again
// with different policy.
type Selection struct {
	Worker            Worker
	RequestedProvider ProviderID
	RequestedModel    string
	Provider          ProviderID
	Transport         Transport
	Model             string
	Reason            string
	Capabilities      Capabilities
}

func (r *Registry) Select(ctx context.Context, req SelectionRequest) (Selection, error) {
	id := req.Provider
	uncovered := id == "" && req.Model != "" && req.UncoveredModels[req.Model]
	if uncovered {
		id = ProviderOpenCode
	} else if id == "" || id == ProviderOpenCode {
		return Selection{}, &Error{Kind: ErrConfigurationInvalid, Provider: id, Diagnostic: "configure a native provider or explicitly mark the model as uncovered"}
	}
	if req.Headless == ACP || (req.Headless != "" && !validName(string(req.Headless))) {
		return Selection{}, &Error{Kind: ErrConfigurationInvalid, Provider: id, Diagnostic: "headless mode must name a non-ACP transport"}
	}
	if !r.providers[id] {
		return Selection{}, &Error{Kind: ErrProviderUnavailable, Provider: id, Diagnostic: "install and configure the selected provider CLI and adapter"}
	}

	s, err := r.selectTransport(ctx, id, ACP, req, "verified ACP")
	// Only an explicit compatibility failure during selection permits the
	// configured headless route. All other failures are returned unchanged.
	if err != nil && err.Kind == ErrTransportUnavailable && req.Headless != "" {
		s, err = r.selectTransport(ctx, id, req.Headless, req, "configured headless mode; ACP unavailable")
	}
	if err != nil {
		return Selection{}, err
	}
	if uncovered {
		s.Reason = "explicitly uncovered model; " + s.Reason
	}
	return s, nil
}

func (r *Registry) selectTransport(ctx context.Context, id ProviderID, transport Transport, req SelectionRequest, reason string) (Selection, *Error) {
	failure := func(kind ErrorKind, diagnostic string, cause error) (Selection, *Error) {
		return Selection{}, &Error{Kind: kind, Provider: id, Transport: transport, Diagnostic: diagnostic, Cause: cause}
	}
	if err := ctx.Err(); err != nil {
		return failure(ErrCancelled, "selection cancelled", err)
	}
	w := r.workers[route{id, transport}]
	if w == nil {
		return failure(ErrTransportUnavailable, "no adapter registered for the selected transport", nil)
	}
	c, err := w.Capabilities(ctx)
	if ctx.Err() != nil {
		return failure(ErrCancelled, "selection cancelled", ctx.Err())
	}
	if err != nil {
		var typed *Error
		if errors.As(err, &typed) {
			copy := *typed
			copy.Provider, copy.Transport = id, transport
			return Selection{}, &copy
		}
		var kind ErrorKind
		if errors.As(err, &kind) {
			return failure(kind, "adapter capability probe failed", err)
		}
		return failure(ErrInternalAdapter, "adapter capability probe failed", err)
	}
	if c.CredentialRef != req.CredentialRef {
		return failure(ErrProviderUnavailable, "adapter is not configured for the selected account", nil)
	}
	if c.Authentication != Supported {
		return failure(ErrAuthenticationRequired, "verify login for the selected account", nil)
	}
	if c.Transports[transport] != Supported || c.Verification.At.IsZero() || c.Verification.TestedRange == "" ||
		c.Runtime != c.Verification.Runtime || c.Runtime.CLIVersion == "" || c.Runtime.AdapterVersion == "" ||
		(transport == ACP && c.Runtime.SDKVersion == "") {
		return failure(ErrTransportUnavailable, "transport is not verified for the installed runtime", nil)
	}
	if req.Policy.RequirePermissionMediation &&
		(c.Features[FeaturePermissionRequests] != Supported || c.Features[FeaturePermissionPause] != Supported) {
		return failure(ErrCapabilityUnsupported, "policy requires verified permission visibility and pause", nil)
	}
	for _, feature := range req.Required {
		if c.Features[feature] != Supported {
			return failure(ErrCapabilityUnsupported, "a policy-required feature is not verified", nil)
		}
	}
	model := req.Model
	if model != "" {
		i := slices.IndexFunc(c.Models, func(m ModelCapability) bool {
			return m.ID != "" && (m.ID == model || slices.Contains(m.Aliases, model))
		})
		if i == -1 {
			return failure(ErrCapabilityUnsupported, "requested model is not verified for the selected transport", nil)
		}
		model = c.Models[i].ID
	}
	return Selection{
		Worker: w, Provider: id, Transport: transport, Model: model,
		RequestedProvider: req.Provider, RequestedModel: req.Model,
		Reason: reason, Capabilities: c,
	}, nil
}
