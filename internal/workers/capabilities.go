package workers

import "time"

// Support is tri-state. Unknown (including the zero value) never satisfies policy.
type Support string

const (
	Unknown     Support = ""
	Unsupported Support = "unsupported"
	Supported   Support = "supported"
)

type Feature string

const (
	FeatureStreaming          Feature = "streaming"
	FeaturePermissionRequests Feature = "permission-requests"
	FeaturePermissionPause    Feature = "permission-pause"
	FeatureCancellation       Feature = "cancellation"
	FeatureResume             Feature = "resume"
	FeatureUsage              Feature = "usage"
	FeatureQuota              Feature = "quota"
	FeatureRateLimit          Feature = "rate-limit"
	FeatureToolControls       Feature = "tool-controls"
	FeatureSandboxControls    Feature = "sandbox-controls"
)

type Runtime struct {
	CLIVersion     string
	AdapterVersion string
	SDKVersion     string
}

// Verification applies only to the exact runtime tested. TestedRange is
// descriptive; an adapter must verify the installed version, not infer support
// from a version string or from the documented range.
type Verification struct {
	At          time.Time
	Runtime     Runtime
	TestedRange string
}

type ModelCapability struct {
	ID            string
	Aliases       []string
	Authoritative bool
}

type SignalCapability struct {
	Unit   string
	Source string
}

// Capabilities describes the installed CLI and the configured account. An
// absent map entry or zero Support means unknown, not unsupported.
type Capabilities struct {
	Runtime            Runtime
	Verification       Verification
	CredentialRef      CredentialRef
	Authentication     Support
	Transports         map[Transport]Support
	Models             []ModelCapability
	Features           map[Feature]Support
	Events             map[EventKind]Support
	CancellationBound  time.Duration
	ResumeRequirements string
	UsageSignals       []SignalCapability
	QuotaSignals       []SignalCapability
	RateLimitSignals   []SignalCapability
	ControlLimits      string
}
