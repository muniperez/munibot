package delivery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
)

const (
	maxSummary = 280
	maxBody    = 8000
)

var (
	jobIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	stateRE  = regexp.MustCompile(`^[a-z_]{1,32}$`)
	secretRE = regexp.MustCompile(`(?i)(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|(?:bearer|basic|token)\s+[A-Za-z0-9._~+/=-]{8,}|authorization:\s*\S+(?:\s+\S+)?|-----BEGIN [A-Z ]*PRIVATE KEY-----)`)
)

// StatusComment is the structured content of a job's status comment. Only
// these fields are rendered; raw logs and diagnostics are never posted.
type StatusComment struct {
	JobID   string
	State   string
	Summary string
	Branch  string
	PRURL   string
}

// Marker returns the hidden marker identifying jobID's status comment and PR.
func Marker(jobID string) (string, error) {
	if !jobIDRE.MatchString(jobID) {
		return "", errors.New("delivery: invalid job ID for marker")
	}
	return "<!-- munibot:job:" + jobID + " -->", nil
}

// Render returns the comment body for s, including the job marker.
func (s StatusComment) Render() (string, error) {
	marker, err := Marker(s.JobID)
	if err != nil {
		return "", err
	}
	if !stateRE.MatchString(s.State) {
		return "", errors.New("delivery: invalid status state")
	}
	var b strings.Builder
	b.WriteString(marker + "\n**MuniBot status:** `" + s.State + "`\n")
	if sum := cleanText(s.Summary, maxSummary); sum != "" {
		b.WriteString("\n" + sum + "\n")
	}
	if branchRE.MatchString(s.Branch) {
		b.WriteString("\nBranch: `" + s.Branch + "`\n")
	}
	if strings.HasPrefix(s.PRURL, "https://") && !strings.ContainsAny(s.PRURL, " \n\r<>`()") {
		b.WriteString("\nDraft PR: " + s.PRURL + "\n")
	}
	return b.String(), nil
}

// PostStatus creates the job's status comment, or updates the existing
// App-authored one found by marker, so retries never duplicate it.
func (d *Delivery) PostStatus(ctx context.Context, repo domain.Repository, issueNumber int, s StatusComment) error {
	body, err := s.Render()
	if err != nil {
		return err
	}
	marker, _ := Marker(s.JobID)
	found, err := d.FindIssueComments(ctx, repo, issueNumber, marker)
	if err != nil {
		return err
	}
	if len(found) > 0 {
		return d.UpdateIssueComment(ctx, repo, found[0].ID, body)
	}
	if _, err := d.CreateIssueComment(ctx, repo, issueNumber, body); err != nil {
		return fmt.Errorf("delivery: post status: %w", err)
	}
	return nil
}

// cleanText redacts secrets, flattens whitespace, defuses mentions and HTML,
// and truncates to limit runes.
func cleanText(s string, limit int) string {
	s = secretRE.ReplaceAllString(s, "[redacted]")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.NewReplacer("@", "@\u200b", "<", "&lt;", ">", "&gt;").Replace(s)
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit]) + "…"
	}
	return s
}

// sanitizeBody is defense in depth for bodies passed to the raw comment
// methods: it redacts secrets and bounds length while keeping the marker.
func sanitizeBody(s string) string {
	s = secretRE.ReplaceAllString(s, "[redacted]")
	if r := []rune(s); len(r) > maxBody {
		s = string(r[:maxBody])
	}
	return s
}
