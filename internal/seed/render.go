package seed

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// ApprovalDisclosure must be shown with every plan digest.
const ApprovalDisclosure = "Approving this digest is a local confirmation, not cryptographic proof of a human's identity, " +
	"and it does not protect a compromised operator workstation."

// PlanDocument is the machine-readable form of a plan.
type PlanDocument struct {
	Plan   *Plan  `json:"plan"`
	Digest Digest `json:"digest"`
}

// MarshalPlanJSON returns an indented machine-readable plan with its digest.
func MarshalPlanJSON(p *Plan, d Digest) ([]byte, error) {
	b, err := json.MarshalIndent(PlanDocument{Plan: p, Digest: d}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode plan: %w", err)
	}
	return b, nil
}

type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err == nil {
		_, ew.err = fmt.Fprintf(ew.w, format, args...)
	}
}

func sortedPairs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, k+"="+m[k])
	}
	return out
}

// RenderPlan writes the human-readable plan, digest, and approval
// disclosure. It never prints secret values because plans contain none.
func RenderPlan(w io.Writer, p *Plan, d Digest) error {
	ew := &errWriter{w: w}
	in := p.Inputs
	ew.printf("Seed plan (schema v%d)\n", p.SchemaVersion)
	ew.printf("  Run:       %s\n", p.RunID)
	ew.printf("  Created:   %s\n", p.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
	ew.printf("  Instance:  %s\n", in.InstanceID)
	ew.printf("  Provider:  %s project=%s region=%s\n", in.Provider.Name, in.Provider.Project, in.Provider.Region)
	ew.printf("  Access:    %s node=%s hostname=%s\n", in.Access.Mode, in.Access.NodeName, in.Access.Hostname)
	owner := in.Owner.Identity
	if owner == "" {
		owner = "(pending enrollment: identity not yet verified)"
	}
	ew.printf("  Owner:     %s via %s\n", owner, in.Owner.Method)
	if len(in.Settings) > 0 {
		ew.printf("  Settings:\n")
		for _, kv := range sortedPairs(in.Settings) {
			ew.printf("    %s\n", kv)
		}
	}
	if len(in.Secrets) > 0 {
		ew.printf("  Secrets (references only):\n")
		for _, s := range in.Secrets {
			ew.printf("    %s from %s %s\n", s.Purpose, s.Source, s.Ref)
		}
	}

	var exposures []Exposure
	ew.printf("\nStages:\n")
	for i, s := range p.Stages {
		ew.printf("  %d. %s [%s]", i+1, s.Name, s.Phase)
		if s.Summary != "" {
			ew.printf(" — %s", s.Summary)
		}
		ew.printf("\n")
		for _, r := range s.Resources {
			id := ""
			if r.ExternalID != "" {
				id = " (" + r.ExternalID + ")"
			}
			ew.printf("     %-9s %s/%s%s %s\n", r.Action, r.Kind, r.Name, id, strings.Join(sortedPairs(r.Desired), " "))
			if r.Risk != "" {
				ew.printf("               risk: %s\n", r.Risk)
			}
		}
		for _, c := range s.Checks {
			ew.printf("     check %-12s %s %s\n", c.Status, c.Name, c.Detail)
		}
		for _, a := range s.Assumptions {
			ew.printf("     assumption: %s\n", a)
		}
		for _, wn := range s.Warnings {
			ew.printf("     warning: %s\n", wn)
		}
		if s.EstimatedCost != "" {
			ew.printf("     estimated cost: %s\n", s.EstimatedCost)
		}
		if s.Compensation != "" {
			ew.printf("     recovery: %s\n", s.Compensation)
		}
		exposures = append(exposures, s.Exposures...)
	}

	ew.printf("\nNetwork exposure:\n")
	if len(exposures) == 0 {
		ew.printf("  none (no public application port)\n")
	}
	for _, x := range exposures {
		kind := "permanent"
		if x.Temporary {
			kind = "temporary"
		}
		ew.printf("  %s %s %s/%s from %s — %s", kind, x.Direction, x.Protocol, x.Port, x.Source, x.Reason)
		if x.RemovalCheck != "" {
			ew.printf("; removal: %s", x.RemovalCheck)
		}
		ew.printf("\n")
	}

	if b := p.Blockers(); len(b) > 0 {
		ew.printf("\nBlockers (plan cannot be applied):\n")
		for _, c := range b {
			ew.printf("  %s: %s\n", c.Name, c.Detail)
		}
	}
	ew.printf("\nDigest: %s\n%s\n", d, ApprovalDisclosure)
	return ew.err
}

// RenderChanges writes the effect-bearing changes of a stale plan.
func RenderChanges(w io.Writer, changes []Change) error {
	ew := &errWriter{w: w}
	ew.printf("The plan's effects changed since it was reviewed. Run plan again and approve the new digest.\n")
	for _, c := range changes {
		ew.printf("  %s: %q → %q\n", c.Field, c.Old, c.New)
	}
	return ew.err
}

// RenderFailure writes a failure report with completed stages and retained
// resources.
func RenderFailure(w io.Writer, f *FailureReport) error {
	ew := &errWriter{w: w}
	ew.printf("Seed run %s stopped at stage %q (%s): %s\n", f.RunID, f.Stage, f.State, f.Message)
	ew.printf("Completed stages: %s\n", strings.Join(f.Completed, ", "))
	ew.printf("Retained resources (nothing was deleted):\n")
	if len(f.Retained) == 0 {
		ew.printf("  none\n")
	}
	for _, r := range f.Retained {
		origin := "reused"
		if r.Created {
			origin = "created by this run"
		}
		ew.printf("  %s/%s %s (%s)\n", r.Kind, r.Name, r.ExternalID, origin)
	}
	switch f.State {
	case StateBlocked:
		ew.printf("Resolve the operator action above, then resume the run with the same digest.\n")
	case StateFailedRecoverable:
		ew.printf("Resume the run with the same digest to reconcile and continue.\n")
	case StateFailedTerminal:
		ew.printf("This run cannot be resumed. Repair manually or plan an explicit destroy.\n")
	}
	return ew.err
}
