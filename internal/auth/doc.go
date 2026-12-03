// Package auth resolves authenticated external identities to MuniBot
// principals and applies the workspace role policy from docs/specs/auth.md.
// Both fail closed: unknown, disabled, or unverifiable records deny, and
// unavailable data returns domain.ErrUnavailable.
package auth
