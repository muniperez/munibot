package seed

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// SchemaVersion is the plan schema produced by this engine. Apply rejects
// plans with any other version.
const SchemaVersion = 1

// Inputs are the resolved, non-secret operator selections a plan is built
// from. Every field is effect-bearing and part of the digest.
type Inputs struct {
	// InstanceID identifies the MuniBot instance being seeded.
	InstanceID string `json:"instance_id"`
	// Provider is the selected provider target.
	Provider ProviderTarget `json:"provider"`
	// Settings holds other resolved selections such as server type, image,
	// release version, and storage choice. Never put secret values here.
	Settings map[string]string `json:"settings,omitempty"`
	// Access is the intended private access mode and identity.
	Access Access `json:"access"`
	// Owner is the owner enrollment method and identity to bind.
	Owner Owner `json:"owner"`
	// Secrets lists every secret the run may use, by reference only.
	Secrets []SecretRef `json:"secrets,omitempty"`
}

// ProviderTarget names the provider account scope a plan targets.
type ProviderTarget struct {
	Name    string `json:"name"`
	Project string `json:"project"`
	Region  string `json:"region"`
}

// Access modes.
const (
	AccessTailscale = "tailscale"
	AccessHeadscale = "headscale"
	AccessPublic    = "public"
)

// Access describes the daemon identity and intended private endpoint.
type Access struct {
	// Mode is AccessTailscale (default), AccessHeadscale, or AccessPublic.
	Mode string `json:"mode"`
	// NodeName is the daemon's tailnet node identity, normally "munibot".
	NodeName string `json:"node_name"`
	// Hostname is the intended console hostname.
	Hostname string `json:"hostname"`
}

// Owner describes how the initial owner will be enrolled.
type Owner struct {
	// Method names the enrollment mechanism.
	Method string `json:"method"`
	// Identity is the human identity to bind, if already known.
	Identity string `json:"identity,omitempty"`
}

// SecretRef names a secret by purpose and source without its value.
type SecretRef struct {
	// Purpose is a stable key such as "hetzner_api_token".
	Purpose string `json:"purpose"`
	// Source is the secret facility, for example "prompt", "env", or "file".
	Source string `json:"source"`
	// Ref locates the secret within Source (an environment variable name or
	// file path), never the value itself.
	Ref string `json:"ref,omitempty"`
	// Fingerprint optionally binds a specific credential without revealing
	// it, for example a keyed hash computed by the secret source.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Resource actions.
const (
	ActionCreate    = "create"
	ActionReuse     = "reuse"
	ActionUpdate    = "update"
	ActionUnchanged = "unchanged"
)

// ResourcePlan is the desired and observed state of one resource.
type ResourcePlan struct {
	// Kind is a provider-neutral kind such as "server" or "firewall".
	Kind string `json:"kind"`
	// Name is the stable, run-attributable name or label of the resource.
	Name string `json:"name"`
	// Action is one of ActionCreate, ActionReuse, ActionUpdate, ActionUnchanged.
	Action string `json:"action"`
	// ExternalID is the provider ID of an existing resource being reused or
	// updated. Empty for resources that do not yet exist.
	ExternalID string `json:"external_id,omitempty"`
	// Desired is the effect-bearing desired configuration.
	Desired map[string]string `json:"desired,omitempty"`
	// Observed is informational and excluded from the digest.
	Observed map[string]string `json:"observed,omitempty"`
	// Risk describes data-loss or replacement risk, if any.
	Risk string `json:"risk,omitempty"`
}

// Exposure is an individually approved network exception.
type Exposure struct {
	Direction string `json:"direction"` // "inbound" or "outbound"
	Protocol  string `json:"protocol"`
	Port      string `json:"port"`
	Source    string `json:"source"`
	Reason    string `json:"reason"`
	Temporary bool   `json:"temporary"`
	// RemovalCheck describes how a temporary exception is removed and
	// verified.
	RemovalCheck string `json:"removal_check,omitempty"`
}

// Check status values.
const (
	CheckPassed       = "passed"
	CheckFailed       = "failed"
	CheckUnverifiable = "unverifiable"
)

// Check is a read-only prerequisite result reported during planning.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	// Blocking marks a failed check that prevents approval.
	Blocking bool `json:"blocking,omitempty"`
}

// StagePlan is what a [Stage] contributes to a plan.
type StagePlan struct {
	Name  string `json:"name"`
	Phase State  `json:"phase"`
	// Summary is a one-line description of the stage's effect.
	Summary      string         `json:"summary,omitempty"`
	Resources    []ResourcePlan `json:"resources,omitempty"`
	Exposures    []Exposure     `json:"exposures,omitempty"`
	Checks       []Check        `json:"checks,omitempty"`
	Warnings     []string       `json:"warnings,omitempty"`
	Assumptions  []string       `json:"assumptions,omitempty"`
	Compensation string         `json:"compensation,omitempty"`
	// Outputs lists output keys the stage must have recorded with
	// [StageContext.RecordOutput] before it counts as succeeded.
	Outputs []string `json:"outputs,omitempty"`
	// EstimatedCost is informational, for example "€4.51/month".
	EstimatedCost string `json:"estimated_cost,omitempty"`
}

// Plan is the reviewable description of a seed run.
type Plan struct {
	SchemaVersion int         `json:"schema_version"`
	RunID         string      `json:"run_id"`
	CreatedAt     time.Time   `json:"created_at"`
	Inputs        Inputs      `json:"inputs"`
	Stages        []StagePlan `json:"stages"`
}

// Blockers returns the failed blocking checks of all stages.
func (p *Plan) Blockers() []Check {
	var out []Check
	for _, s := range p.Stages {
		for _, c := range s.Checks {
			if c.Blocking && c.Status != CheckPassed {
				out = append(out, c)
			}
		}
	}
	return out
}

// Secret returns the declared reference for purpose.
func (p *Plan) Secret(purpose string) (SecretRef, bool) {
	for _, s := range p.Inputs.Secrets {
		if s.Purpose == purpose {
			return s, true
		}
	}
	return SecretRef{}, false
}

var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateRunID reports whether id is safe to use as a run identifier and
// journal file name.
func ValidateRunID(id string) error {
	if !runIDPattern.MatchString(id) {
		return fmt.Errorf("%w: invalid run id %q", ErrInvalidPlan, id)
	}
	return nil
}

// Validate checks the shape of the inputs.
func (in Inputs) Validate() error {
	var errs []error
	if in.InstanceID == "" {
		errs = append(errs, errors.New("instance_id is required"))
	}
	if in.Provider.Name == "" {
		errs = append(errs, errors.New("provider.name is required"))
	}
	switch in.Access.Mode {
	case AccessTailscale, AccessHeadscale, AccessPublic:
	default:
		errs = append(errs, fmt.Errorf("access.mode %q is not supported", in.Access.Mode))
	}
	if in.Access.NodeName == "" {
		errs = append(errs, errors.New("access.node_name is required"))
	}
	if in.Owner.Method == "" {
		errs = append(errs, errors.New("owner.method is required"))
	}
	seen := map[string]bool{}
	for _, s := range in.Secrets {
		if s.Purpose == "" || s.Source == "" {
			errs = append(errs, errors.New("secrets need purpose and source"))
		}
		if seen[s.Purpose] {
			errs = append(errs, fmt.Errorf("duplicate secret purpose %q", s.Purpose))
		}
		seen[s.Purpose] = true
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPlan, err)
	}
	return nil
}

// Validate checks the plan's schema and structure.
func (p *Plan) Validate() error {
	if p == nil {
		return fmt.Errorf("%w: no plan", ErrInvalidPlan)
	}
	if p.SchemaVersion != SchemaVersion {
		return fmt.Errorf("%w: plan schema %d, engine supports %d", ErrUnsupportedPlan, p.SchemaVersion, SchemaVersion)
	}
	if err := ValidateRunID(p.RunID); err != nil {
		return err
	}
	if err := p.Inputs.Validate(); err != nil {
		return err
	}
	return validateStagePlans(p.Stages)
}

func validateStagePlans(stages []StagePlan) error {
	seen := map[string]bool{}
	last := -1
	for _, s := range stages {
		if s.Name == "" {
			return fmt.Errorf("%w: stage without name", ErrInvalidPlan)
		}
		if seen[s.Name] {
			return fmt.Errorf("%w: duplicate stage %q", ErrInvalidPlan, s.Name)
		}
		seen[s.Name] = true
		idx := phaseIndex(s.Phase)
		if idx < 0 {
			return fmt.Errorf("%w: stage %q has invalid phase %q", ErrInvalidPlan, s.Name, s.Phase)
		}
		if idx < last {
			return fmt.Errorf("%w: stage %q phase %q is out of lifecycle order", ErrInvalidPlan, s.Name, s.Phase)
		}
		last = idx
		for _, r := range s.Resources {
			switch r.Action {
			case ActionCreate, ActionReuse, ActionUpdate, ActionUnchanged:
			default:
				return fmt.Errorf("%w: stage %q resource %s/%s has invalid action %q", ErrInvalidPlan, s.Name, r.Kind, r.Name, r.Action)
			}
		}
	}
	return nil
}
