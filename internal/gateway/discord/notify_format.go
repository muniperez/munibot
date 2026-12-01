package discord

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Discord limits message content to 2000 characters.
const maxContentRunes = 2000

func jobMarker(jobID domain.JobID) string {
	return "munibot:job:" + jobID.String()
}

// markerLine is the last line of every bot message for a job. Lookups match
// it exactly, so a message that merely mentions the marker is not adopted.
func markerLine(jobID domain.JobID) string {
	return "ref: " + jobMarker(jobID)
}

func hasMarkerLine(content, line string) bool {
	for _, l := range strings.Split(content, "\n") {
		if strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}

func shortID(jobID domain.JobID) string {
	return jobID.String()[:8]
}

func threadName(jobID domain.JobID) string {
	return "munibot job " + shortID(jobID)
}

func anchorContent(jobID domain.JobID) string {
	return fmt.Sprintf("MuniBot job `%s` status\n%s", shortID(jobID), markerLine(jobID))
}

// statusMessage renders a job notification with its gate buttons. The body is
// truncated to fit Discord's limit, but the marker line is always kept. An
// empty component list clears buttons from the previous message.
func statusMessage(n ports.JobNotification, gate *GateInstance) (string, []discordgo.MessageComponent, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "**Job `%s`**: %s\n", shortID(n.JobID), n.State)
	if n.Summary != "" {
		fmt.Fprintf(&b, "%s\n", redact(n.Summary))
	}
	if n.HoldReason != "" {
		fmt.Fprintf(&b, "Hold: %s\n", redact(n.HoldReason))
	}
	if n.NextStep != "" {
		fmt.Fprintf(&b, "Next: %s\n", redact(n.NextStep))
	}
	if n.GateKind != "" && gate != nil {
		fmt.Fprintf(&b, "Awaiting %s approval.\n", n.GateKind)
	}
	for _, l := range n.Links {
		fmt.Fprintf(&b, "%s: %s\n", redact(l.Label), redact(l.URL))
	}

	components := []discordgo.MessageComponent{}
	if gate != nil {
		approve, err := FormatGateButtonID(gate.GateID, gate.Revision, domain.GateApprove)
		if err != nil {
			return "", nil, err
		}
		reject, err := FormatGateButtonID(gate.GateID, gate.Revision, domain.GateReject)
		if err != nil {
			return "", nil, err
		}
		components = append(components, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: "Approve", Style: discordgo.SuccessButton, CustomID: approve},
			discordgo.Button{Label: "Reject", Style: discordgo.DangerButton, CustomID: reject},
		}})
	}

	marker := markerLine(n.JobID)
	return truncateKeepingMarker(b.String(), marker), components, nil
}

// truncateKeepingMarker bounds body plus marker line to Discord's limit. It
// cuts the body, never the marker.
func truncateKeepingMarker(body, marker string) string {
	budget := maxContentRunes - len([]rune(marker)) - 1
	runes := []rune(strings.TrimRight(body, "\n"))
	if len(runes) > budget {
		runes = append(runes[:budget-1], '…')
	}
	return string(runes) + "\n" + marker
}

// chunkContent splits s into Discord-sized messages on rune boundaries.
func chunkContent(s string) []string {
	runes := []rune(s)
	var out []string
	for len(runes) > maxContentRunes {
		out = append(out, string(runes[:maxContentRunes]))
		runes = runes[maxContentRunes:]
	}
	return append(out, string(runes))
}

var secretPatterns = []*regexp.Regexp{
	// Discord bot tokens.
	regexp.MustCompile(`[MNO][A-Za-z\d_-]{23,}\.[\w-]{6}\.[\w-]{27,}`),
	// GitHub tokens and fine-grained PATs.
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	// API keys in the sk-... style.
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`),
	// Bearer credentials.
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{16,}`),
	// key=value and key: value assignments of secret-looking names.
	regexp.MustCompile(`(?i)((?:token|secret|password|passwd|api[_-]?key|authorization)["']?\s*[:=]\s*["']?)[^\s"',;]+`),
}

const redactedText = "[REDACTED]"

// redact removes secret-looking values from text before it leaves the process.
func redact(s string) string {
	for _, re := range secretPatterns {
		if re.NumSubexp() == 1 {
			s = re.ReplaceAllString(s, "$1"+redactedText)
			continue
		}
		s = re.ReplaceAllString(s, redactedText)
	}
	return s
}
