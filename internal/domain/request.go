package domain

import (
	"fmt"
	"time"
)

// Source is the channel a request or action came from.
type Source string

// Sources.
const (
	SourceDiscord Source = "discord"
	SourceGitHub  Source = "github"
	SourceConsole Source = "console"
	// SourceSystem marks policy-driven actions such as gate timeouts.
	SourceSystem Source = "system"
)

// SourceRef identifies the stable external event behind a request or action.
// Key is the workspace-scoped idempotency key: replaying the same
// (WorkspaceID, Source, Key) must return the original result. EventID and
// URL are optional diagnostic references.
type SourceRef struct {
	Source  Source
	Key     string
	EventID string
	URL     string
}

// Validate requires a source and key.
func (s SourceRef) Validate() error {
	if s.Source == "" || s.Key == "" {
		return Permanent(KindInvalid, "source_incomplete", "source reference requires source and key", nil)
	}
	return nil
}

// GitHubIntakeKey is the dedup key for a GitHub label-triggered request:
// (repository_id, issue_number, labeled_event_id), scoped by workspace and
// the github source.
func GitHubIntakeKey(repositoryID int64, issueNumber int, labeledEventID int64) string {
	return fmt.Sprintf("repo/%d/issue/%d/labeled/%d", repositoryID, issueNumber, labeledEventID)
}

// Repository identifies a GitHub repository by its stable numeric ID.
// Owner and Name are display data.
type Repository struct {
	ID             int64
	Owner          string
	Name           string
	InstallationID int64
}

// FullName returns "owner/name".
func (r Repository) FullName() string { return r.Owner + "/" + r.Name }

// Check is a trusted, configured validation command.
type Check struct {
	ID      string
	Argv    []string
	Dir     string
	Timeout time.Duration
}

// Project binds a repository to a workspace with its delivery and policy
// configuration. Secrets are referenced, never stored.
type Project struct {
	ID ProjectID
	Ownership
	Name       string
	Repository Repository
	// BaseRef is the allowed base branch for job branches and draft PRs.
	BaseRef string
	Checks  []Check
	Policy  PolicySnapshot
	// ProtectedPathOptIns lists CI/protected paths that plans may own.
	ProtectedPathOptIns []string
	// ExtraProtectedPaths adds project-specific protected paths.
	ExtraProtectedPaths []string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// IssueRef is an authorized same-project GitHub issue reference.
type IssueRef struct {
	RepositoryID int64
	IssueID      int64
	Number       int
	URL          string
}

// IssueSnapshot is the immutable, verified, label-time issue content and its
// intake evidence. It is untrusted task data for the planner.
type IssueSnapshot struct {
	Title string
	Body  string
	// LabeledEventID and LabeledAt identify the admitting `labeled` event.
	LabeledEventID int64
	LabeledAt      time.Time
	// LabelActorSubject is the stable GitHub user ID of the label actor.
	LabelActorSubject string
	// TitleChangedAt and BodyEditedAt are the edit-verification evidence;
	// zero means the authoritative source reported no edit.
	TitleChangedAt time.Time
	BodyEditedAt   time.Time
}

// Request is a normalized, authorized work request. Its owner is the
// requesting user. It is unique per (WorkspaceID, Source.Source, Source.Key).
type Request struct {
	ID RequestID
	Ownership
	// PrincipalID is the principal the requester authenticated with.
	PrincipalID PrincipalID
	ProjectID   ProjectID
	Source      SourceRef
	// Text is the bounded, redacted request text.
	Text string
	// Issue is optional context; Snapshot is set only for GitHub intake.
	Issue      *IssueRef
	Snapshot   *IssueSnapshot
	ReceivedAt time.Time
}

// Validate checks required fields.
func (r Request) Validate() error {
	if err := r.Ownership.Validate(); err != nil {
		return err
	}
	if r.ID.IsZero() || r.ProjectID.IsZero() {
		return Permanent(KindInvalid, "request_incomplete", "request requires id and project", nil)
	}
	return r.Source.Validate()
}
