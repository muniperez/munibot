package seed

// State is the lifecycle state of a seed run.
type State string

// Run lifecycle states from docs/specs/seed.md "State machine and journal".
const (
	StateDraft             State = "draft"
	StatePlanned           State = "planned"
	StateApproved          State = "approved"
	StateProvisioning      State = "provisioning"
	StateConfiguring       State = "configuring"
	StateJoiningTailnet    State = "joining_tailnet"
	StateEnrollingOwner    State = "enrolling_owner"
	StateVerifying         State = "verifying"
	StateComplete          State = "complete"
	StateBlocked           State = "blocked"
	StateFailedRecoverable State = "failed_recoverable"
	StateFailedTerminal    State = "failed_terminal"
	StateCancelled         State = "cancelled"
)

// phaseOrder lists the states a stage may run in, in lifecycle order.
var phaseOrder = []State{
	StateProvisioning,
	StateConfiguring,
	StateJoiningTailnet,
	StateEnrollingOwner,
	StateVerifying,
}

func phaseIndex(s State) int {
	for i, p := range phaseOrder {
		if p == s {
			return i
		}
	}
	return -1
}

// IsPhase reports whether s is a state in which stages execute.
func (s State) IsPhase() bool { return phaseIndex(s) >= 0 }

// IsActive reports whether the run is approved or executing stages.
func (s State) IsActive() bool { return s == StateApproved || s.IsPhase() }

// IsResumable reports whether [Engine.Resume] accepts a run in state s.
// Phase states are included because a local process interruption leaves the
// run in the state it was executing.
func (s State) IsResumable() bool {
	return s.IsPhase() || s == StateBlocked || s == StateFailedRecoverable
}

// IsTerminal reports whether no further transition is allowed.
func (s State) IsTerminal() bool {
	return s == StateComplete || s == StateFailedTerminal || s == StateCancelled
}

// CanTransition reports whether the lifecycle allows from → to.
func CanTransition(from, to State) bool {
	switch {
	case from == StateDraft:
		return to == StatePlanned
	case from == StatePlanned:
		return to == StateApproved || to == StateCancelled
	case from == StateApproved && to == StateCancelled:
		return true
	case from.IsActive() && (to == StateBlocked || to == StateFailedRecoverable || to == StateFailedTerminal):
		return true
	case from == StateApproved:
		return to.IsPhase() || to == StateComplete
	case from.IsPhase():
		// Resume may revisit an earlier phase when reconciliation finds that
		// a completed stage's postcondition no longer holds.
		return to.IsPhase() || to == StateComplete
	case from == StateBlocked || from == StateFailedRecoverable:
		return to.IsPhase() || to == StateComplete || to == StateFailedTerminal
	}
	return false
}
