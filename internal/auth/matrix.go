package auth

import "github.com/muniperez/munibot/internal/domain"

// grants is the role and action matrix from docs/specs/auth.md. An action or
// role not listed is denied. No role is ever granted access to secrets.
var grants = map[domain.Role]map[domain.Action]bool{
	domain.RoleOwner: {
		domain.ActionRead:               true,
		domain.ActionChat:               true,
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
