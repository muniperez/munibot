package domain

import "time"

// ApprovalPolicy selects which human gates a job has. It is snapshotted at
// intake; later policy changes never weaken an existing job's gates.
type ApprovalPolicy string

// Approval policies (docs/specs/orchestration.md Lifecycle and gates).
const (
	// PolicyNone runs without gates and publishes a draft PR. Default.
	PolicyNone ApprovalPolicy = "none"
	// PolicyPlan gates dispatch on plan approval.
	PolicyPlan ApprovalPolicy = "plan"
	// PolicyPlanAndPublish gates both dispatch and publication.
	PolicyPlanAndPublish ApprovalPolicy = "plan_and_publish"
)

// DefaultApprovalPolicy is used when none is configured.
const DefaultApprovalPolicy = PolicyNone

// ParseApprovalPolicy parses a policy. "" yields the default; unknown values
// are rejected.
func ParseApprovalPolicy(s string) (ApprovalPolicy, error) {
	if s == "" {
		return DefaultApprovalPolicy, nil
	}
	p := ApprovalPolicy(s)
	switch p {
	case PolicyNone, PolicyPlan, PolicyPlanAndPublish:
		return p, nil
	}
	return "", Permanent(KindInvalid, "unknown_policy", "unknown approval policy", nil)
}

// RequiresGate reports whether the policy requires a gate of kind k.
func (p ApprovalPolicy) RequiresGate(k GateKind) bool {
	switch k {
	case GatePlan:
		return p == PolicyPlan || p == PolicyPlanAndPublish
	case GatePublish:
		return p == PolicyPlanAndPublish
	}
	return false
}

// PolicySnapshot is the effective job policy captured at intake.
type PolicySnapshot struct {
	Approval ApprovalPolicy
	// GateTimeout, when positive, expires open gates; zero means never.
	GateTimeout time.Duration
}

// GateKind is the kind of human approval gate.
type GateKind string

// Gate kinds.
const (
	GatePlan    GateKind = "plan"
	GatePublish GateKind = "publish"
)

// GateDecision is a human decision on an open gate.
type GateDecision string

// Gate decisions. Revise is valid only for a plan gate before dispatch.
const (
	GateApprove GateDecision = "approve"
	GateReject  GateDecision = "reject"
	GateRevise  GateDecision = "revise"
)

// GateBinding is the candidate a gate decision applies to. A plan gate
// binds only PlanRevision; a publish gate binds all four fields.
type GateBinding struct {
	PlanRevision     int
	ValidatedHeadSHA string
	RepositoryID     int64
	BaseRef          string
}

// Matches reports whether b binds the same candidate as cur for a gate of
// kind k.
func (b GateBinding) Matches(k GateKind, cur GateBinding) bool {
	if k == GatePlan {
		return b.PlanRevision > 0 && b.PlanRevision == cur.PlanRevision
	}
	return b.PlanRevision > 0 && b.ValidatedHeadSHA != "" && b.RepositoryID != 0 && b.BaseRef != "" && b == cur
}

// Gate is an open approval gate. Its one-use token is bound to Binding;
// changing a bound input on the job invalidates the gate.
type Gate struct {
	Kind  GateKind
	Token string
	GateBinding
	OpenedAt time.Time
	// ExpiresAt is zero when the gate does not expire.
	ExpiresAt time.Time
}

// Expired reports whether the gate has expired at now.
func (g Gate) Expired(now time.Time) bool {
	return !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt)
}
