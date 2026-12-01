package discord

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
)

// Discord limits a component custom ID to 100 characters.
const maxCustomIDLen = 100

const gateButtonPrefix = "munibot:gate:v1:"

// GateButton is a decoded gate decision button. GateID and Revision bind the
// decision to one gate instance; the inbound handler resolves that instance's
// one-use token itself, so no token is ever sent to Discord.
type GateButton struct {
	GateID   string
	Revision int
	Decision domain.GateDecision
}

// GateID returns the identifier of a job's gate of kind. It contains no ':'.
func GateID(jobID domain.JobID, kind domain.GateKind) string {
	return jobID.String() + "." + string(kind)
}

// FormatGateButtonID encodes a gate decision as a custom ID of the form
// "munibot:gate:v1:<gateID>:<revision>:<decision>".
func FormatGateButtonID(gateID string, revision int, decision domain.GateDecision) (string, error) {
	if gateID == "" || strings.Contains(gateID, ":") {
		return "", domain.Permanent(domain.KindInvalid, "gate_button_invalid", "gate ID must be non-empty and contain no ':'", nil)
	}
	if revision <= 0 {
		return "", domain.Permanent(domain.KindInvalid, "gate_button_invalid", "gate button requires a positive revision", nil)
	}
	if !validButtonDecision(decision) {
		return "", domain.Permanent(domain.KindInvalid, "gate_button_invalid", "unknown gate decision", nil)
	}
	id := fmt.Sprintf("%s%s:%d:%s", gateButtonPrefix, gateID, revision, decision)
	if len(id) > maxCustomIDLen {
		return "", domain.Permanent(domain.KindInvalid, "gate_button_too_long", "gate button ID exceeds 100 characters", nil)
	}
	return id, nil
}

// ParseGateButtonID decodes a custom ID produced by [FormatGateButtonID].
// Anything else is rejected, so unrelated component interactions are ignored.
func ParseGateButtonID(id string) (GateButton, error) {
	invalid := domain.Permanent(domain.KindInvalid, "gate_button_invalid", "not a gate button ID", nil)
	rest, ok := strings.CutPrefix(id, gateButtonPrefix)
	if !ok {
		return GateButton{}, invalid
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 || parts[0] == "" {
		return GateButton{}, invalid
	}
	revision, err := strconv.Atoi(parts[1])
	if err != nil || revision <= 0 {
		return GateButton{}, invalid
	}
	decision := domain.GateDecision(parts[2])
	if !validButtonDecision(decision) {
		return GateButton{}, invalid
	}
	return GateButton{GateID: parts[0], Revision: revision, Decision: decision}, nil
}

func validButtonDecision(d domain.GateDecision) bool {
	return d == domain.GateApprove || d == domain.GateReject || d == domain.GateRevise
}
