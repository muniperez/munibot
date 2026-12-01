package auth

import "github.com/muniperez/munibot/internal/domain"

// ActionInspectJob inspects a job in detail (events, plan, runs). The spec
// grants it to owners and operators only, separately from the viewer-readable
// status in domain.ActionRead. It is defined here because internal/domain is
// frozen; a domain constant is proposed on issue #30.
const ActionInspectJob domain.Action = "job.inspect"

// grants is the role and action matrix from docs/specs/auth.md. An action or
// role not listed is denied. No role is ever granted access to secrets.
var grants = map[domain.Role]map[domain.Action]bool{
	domain.RoleOwner: {
		domain.ActionRead:               true,
		domain.ActionChat:               true,
		ActionInspectJob:                true,
		domain.ActionSubmitWork:         true,
		domain.ActionCancelJob:          true,
		domain.ActionRetryJob:           true,
		domain.ActionDecideGate:         true,
		domain.ActionPublish:            true,
		domain.ActionConfigureWorkspace: true,
		domain.ActionManageMembers:      true,
		domain.ActionTransferOwnership:  true,
	},
	domain.RoleOperator: {
		domain.ActionRead:       true,
		domain.ActionChat:       true,
		ActionInspectJob:        true,
		domain.ActionSubmitWork: true,
		domain.ActionCancelJob:  true,
		domain.ActionRetryJob:   true,
		domain.ActionDecideGate: true,
		domain.ActionPublish:    true,
	},
	domain.RoleViewer: {
		domain.ActionRead: true,
	},
}

// validAction reports whether action is defined by the matrix.
func validAction(action domain.Action) bool {
	return action.Valid() || action == ActionInspectJob
}

// roleAllows reports whether role grants action.
func roleAllows(role domain.Role, action domain.Action) bool {
	return grants[role][action]
}

// auditedOnAllow reports whether an allowed action is security-sensitive and
// therefore audited. Every denial is audited regardless.
func auditedOnAllow(action domain.Action) bool {
	switch action {
	case domain.ActionRead, domain.ActionChat:
		return false
	}
	return true
}
