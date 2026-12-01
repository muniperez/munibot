package seed

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// CanonicalFormat identifies the canonical serialization hashed into a
// [Digest]. Changing the canonical rules requires a new format string.
const CanonicalFormat = "munibot.seed.plan.canonical/v1"

const digestPrefix = "sha256:"

// Digest is the approval handle for a plan: "sha256:" followed by 64
// lowercase hex characters of SHA-256 over [CanonicalJSON].
type Digest string

// ParseDigest validates s and returns it as a Digest. It does not normalize
// case or whitespace: the operator must supply the exact displayed digest.
func ParseDigest(s string) (Digest, error) {
	if s == "" {
		return "", ErrMissingDigest
	}
	hexPart, ok := strings.CutPrefix(s, digestPrefix)
	if !ok || len(hexPart) != sha256.Size*2 {
		return "", fmt.Errorf("%w: want %s<64 lowercase hex>", ErrMalformedDigest, digestPrefix)
	}
	for _, c := range hexPart {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("%w: want %s<64 lowercase hex>", ErrMalformedDigest, digestPrefix)
		}
	}
	return Digest(s), nil
}

// String returns the digest text.
func (d Digest) String() string { return string(d) }

// Canonical rules (format v1):
//
//   - Only effect-bearing fields are included: schema version, run ID,
//     inputs (instance, provider, settings, access, owner method/identity,
//     secret references), stage names and phases in execution order, and per
//     resource its kind, name, action, external ID, and desired settings, plus
//     every network exposure, plus the name and status of every blocking
//     check (so removing or downgrading a required check changes the digest).
//   - Excluded: creation time, observed state, non-blocking checks and all
//     check details, warnings,
//     assumptions, summaries, compensation notes, risks, and cost estimates.
//   - Stage order is significant. Resources, exposures, blocking checks, and
//     secret references are sorted; maps are emitted with sorted keys.
//   - The document is compact JSON from encoding/json with HTML escaping
//     disabled and no trailing newline.
type canonicalPlan struct {
	Format        string            `json:"format"`
	SchemaVersion int               `json:"schema_version"`
	RunID         string            `json:"run_id"`
	InstanceID    string            `json:"instance_id"`
	Provider      ProviderTarget    `json:"provider"`
	Settings      map[string]string `json:"settings"`
	Access        Access            `json:"access"`
	Owner         Owner             `json:"owner"`
	Secrets       []SecretRef       `json:"secrets"`
	Stages        []canonicalStage  `json:"stages"`
}

type canonicalStage struct {
	Name      string              `json:"name"`
	Phase     State               `json:"phase"`
	Resources []canonicalResource `json:"resources"`
	Exposures []Exposure          `json:"exposures"`
	Checks    []canonicalCheck    `json:"blocking_checks"`
}

type canonicalCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type canonicalResource struct {
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	Action     string            `json:"action"`
	ExternalID string            `json:"external_id"`
	Desired    map[string]string `json:"desired"`
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func canonicalize(p *Plan) canonicalPlan {
	c := canonicalPlan{
		Format:        CanonicalFormat,
		SchemaVersion: p.SchemaVersion,
		RunID:         p.RunID,
		InstanceID:    p.Inputs.InstanceID,
		Provider:      p.Inputs.Provider,
		Settings:      nonNilMap(p.Inputs.Settings),
		Access:        p.Inputs.Access,
		Owner:         p.Inputs.Owner,
		Secrets:       slices.Clone(p.Inputs.Secrets),
		Stages:        make([]canonicalStage, 0, len(p.Stages)),
	}
	if c.Secrets == nil {
		c.Secrets = []SecretRef{}
	}
	slices.SortFunc(c.Secrets, func(a, b SecretRef) int {
		return cmp.Or(cmp.Compare(a.Purpose, b.Purpose), cmp.Compare(a.Source, b.Source),
			cmp.Compare(a.Ref, b.Ref), cmp.Compare(a.Fingerprint, b.Fingerprint))
	})
	for _, s := range p.Stages {
		cs := canonicalStage{
			Name:      s.Name,
			Phase:     s.Phase,
			Resources: make([]canonicalResource, 0, len(s.Resources)),
			Exposures: slices.Clone(s.Exposures),
			Checks:    []canonicalCheck{},
		}
		for _, c := range s.Checks {
			if c.Blocking {
				cs.Checks = append(cs.Checks, canonicalCheck{Name: c.Name, Status: c.Status})
			}
		}
		slices.SortFunc(cs.Checks, func(a, b canonicalCheck) int {
			return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Status, b.Status))
		})
		for _, r := range s.Resources {
			cs.Resources = append(cs.Resources, canonicalResource{
				Kind: r.Kind, Name: r.Name, Action: r.Action,
				ExternalID: r.ExternalID, Desired: nonNilMap(r.Desired),
			})
		}
		slices.SortFunc(cs.Resources, func(a, b canonicalResource) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
		})
		if cs.Exposures == nil {
			cs.Exposures = []Exposure{}
		}
		slices.SortFunc(cs.Exposures, compareExposure)
		c.Stages = append(c.Stages, cs)
	}
	return c
}

func compareExposure(a, b Exposure) int {
	return cmp.Or(cmp.Compare(a.Direction, b.Direction), cmp.Compare(a.Protocol, b.Protocol),
		cmp.Compare(a.Port, b.Port), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Reason, b.Reason),
		cmp.Compare(boolInt(a.Temporary), boolInt(b.Temporary)), cmp.Compare(a.RemovalCheck, b.RemovalCheck))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CanonicalJSON returns the canonical serialization hashed by [ComputeDigest].
func CanonicalJSON(p *Plan) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(canonicalize(p)); err != nil {
		return nil, fmt.Errorf("encode canonical plan: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// ComputeDigest returns the digest of p's effect-bearing fields.
func ComputeDigest(p *Plan) (Digest, error) {
	b, err := CanonicalJSON(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return Digest(digestPrefix + hex.EncodeToString(sum[:])), nil
}

// Change is one effect-bearing field that differs between two plans.
type Change struct {
	Field string `json:"field"`
	Old   string `json:"old,omitempty"`
	New   string `json:"new,omitempty"`
}

// Diff lists effect-bearing differences from old to new, sorted by field.
// Resource, exposure, and secret paths are keyed by identity rather than
// position so that reordering never shows up as a change.
func Diff(oldPlan, newPlan *Plan) []Change {
	a, b := flatten(canonicalize(oldPlan)), flatten(canonicalize(newPlan))
	keys := slices.Sorted(maps.Keys(a))
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out []Change
	for _, k := range keys {
		if a[k] != b[k] {
			out = append(out, Change{Field: k, Old: a[k], New: b[k]})
		}
	}
	return out
}

func flatten(c canonicalPlan) map[string]string {
	m := map[string]string{
		"schema_version":   fmt.Sprint(c.SchemaVersion),
		"run_id":           c.RunID,
		"instance_id":      c.InstanceID,
		"provider.name":    c.Provider.Name,
		"provider.project": c.Provider.Project,
		"provider.region":  c.Provider.Region,
		"access.mode":      c.Access.Mode,
		"access.node_name": c.Access.NodeName,
		"access.hostname":  c.Access.Hostname,
		"owner.method":     c.Owner.Method,
		"owner.identity":   c.Owner.Identity,
	}
	for k, v := range c.Settings {
		m["settings."+k] = v
	}
	for _, s := range c.Secrets {
		p := "secrets[" + s.Purpose + "]"
		m[p+".source"] = s.Source
		m[p+".ref"] = s.Ref
		m[p+".fingerprint"] = s.Fingerprint
	}
	order := make([]string, 0, len(c.Stages))
	for _, s := range c.Stages {
		order = append(order, s.Name+":"+string(s.Phase))
		sp := "stages[" + s.Name + "]"
		for _, r := range s.Resources {
			rp := sp + ".resources[" + r.Kind + "/" + r.Name + "]"
			m[rp+".action"] = r.Action
			m[rp+".external_id"] = r.ExternalID
			for k, v := range r.Desired {
				m[rp+".desired."+k] = v
			}
		}
		for _, c := range s.Checks {
			m[sp+".blocking_checks["+c.Name+"]"] = c.Status
		}
		for _, e := range s.Exposures {
			ep := fmt.Sprintf("%s.exposures[%s %s/%s from %s]", sp, e.Direction, e.Protocol, e.Port, e.Source)
			m[ep] = fmt.Sprintf("reason=%q temporary=%t removal=%q", e.Reason, e.Temporary, e.RemovalCheck)
		}
	}
	m["stages"] = strings.Join(order, ",")
	return m
}
