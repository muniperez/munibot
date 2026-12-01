package discord

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Discord limits message content to 2000 characters.
const maxContentRunes = 2000

// Custom IDs for gate buttons. They are "munibot:gate:<job>:<kind>:<decision>".
// The inbound handler resolves the job's open gate and its exact token; the
// notification never carries a token.
const gateCustomIDPrefix = "munibot:gate:"

// GateCustomID returns the button custom ID for a gate decision on a job.
func GateCustomID(jobID domain.JobID, kind domain.GateKind, decision domain.GateDecision) string {
	return fmt.Sprintf("%s%s:%s:%s", gateCustomIDPrefix, jobID, kind, decision)
}

func jobMarker(jobID domain.JobID) string {
	return "munibot:job:" + jobID.String()
}

func shortID(jobID domain.JobID) string {
	return jobID.String()[:8]
}

func threadName(jobID domain.JobID) string {
	return "munibot job " + shortID(jobID)
}

func anchorContent(jobID domain.JobID) string {
	return fmt.Sprintf("MuniBot job `%s` status. ref: %s", shortID(jobID), jobMarker(jobID))
}

// statusContent renders a job notification and its gate buttons. An empty
// component list clears buttons from the previous message.
func statusContent(n ports.JobNotification) (string, []discordgo.MessageComponent) {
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
	if n.GateKind != "" {
		fmt.Fprintf(&b, "Awaiting %s approval.\n", n.GateKind)
	}
	for _, l := range n.Links {
		fmt.Fprintf(&b, "%s: %s\n", redact(l.Label), redact(l.URL))
	}
	fmt.Fprintf(&b, "ref: %s", jobMarker(n.JobID))

	components := []discordgo.MessageComponent{}
	if n.GateKind != "" {
		components = append(components, discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Approve",
				Style:    discordgo.SuccessButton,
				CustomID: GateCustomID(n.JobID, n.GateKind, domain.GateApprove),
			},
			discordgo.Button{
				Label:    "Reject",
				Style:    discordgo.DangerButton,
				CustomID: GateCustomID(n.JobID, n.GateKind, domain.GateReject),
			},
		}})
	}
	return truncate(b.String()), components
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

// truncate bounds a single status message to Discord's limit.
func truncate(s string) string {
	if utf8.RuneCountInString(s) <= maxContentRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxContentRunes-1]) + "…"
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
