package postgres

import (
	"context"

	"github.com/muniperez/munibot/internal/domain"
)

const requestCols = `id, workspace_id, owner_id, principal_id, project_id, source, source_key, source_event_id,
	source_url, text, issue_repository_id, issue_id, issue_number, issue_url, snapshot, received_at`

func scanRequest(row rowScanner) (domain.Request, error) {
	var (
		r                  domain.Request
		src                string
		issueRepo, issueID *int64
		issueNum           *int
		issueURL           string
		snap               []byte
	)
	err := row.Scan(&r.ID, &r.WorkspaceID, &r.OwnerID, &r.PrincipalID, &r.ProjectID, &src, &r.Source.Key,
		&r.Source.EventID, &r.Source.URL, &r.Text, &issueRepo, &issueID, &issueNum, &issueURL, &snap, &r.ReceivedAt)
	if err != nil {
		return domain.Request{}, err
	}
	r.Source.Source = domain.Source(src)
	r.ReceivedAt = utc(r.ReceivedAt)
	if issueNum != nil {
		ref := domain.IssueRef{Number: *issueNum, URL: issueURL}
		if issueRepo != nil {
			ref.RepositoryID = *issueRepo
		}
		if issueID != nil {
			ref.IssueID = *issueID
		}
		r.Issue = &ref
	}
	if r.Snapshot, err = unmarshalOpt[domain.IssueSnapshot](snap); err != nil {
		return domain.Request{}, err
	}
	return r, nil
}

// CreateRequest inserts r, or returns the existing request with the same
// (workspace, source, key) and created=false.
func (s *WorkStore) CreateRequest(ctx context.Context, r domain.Request) (domain.Request, bool, error) {
	if err := r.Validate(); err != nil {
		return domain.Request{}, false, err
	}
	var issueRepo, issueID *int64
	var issueNum *int
	var issueURL string
	if r.Issue != nil {
		issueRepo, issueID, issueNum, issueURL = &r.Issue.RepositoryID, &r.Issue.IssueID, &r.Issue.Number, r.Issue.URL
	}
	snap, err := optJSON(r.Snapshot)
	if err != nil {
		return domain.Request{}, false, err
	}
	q := s.db.Querier(ctx)
	tag, err := q.Exec(ctx, `INSERT INTO requests (`+requestCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT (workspace_id, source, source_key) DO NOTHING`,
		r.ID, r.WorkspaceID, r.OwnerID, r.PrincipalID, r.ProjectID, string(r.Source.Source), r.Source.Key,
		r.Source.EventID, r.Source.URL, r.Text, issueRepo, issueID, issueNum, issueURL, snap, r.ReceivedAt.UTC())
	if err != nil {
		return domain.Request{}, false, workErr("create request", err)
	}
	if tag.RowsAffected() == 1 {
		stored, err := s.GetRequest(ctx, r.WorkspaceID, r.ID)
		return stored, err == nil, err
	}
	existing, err := s.RequestBySource(ctx, r.WorkspaceID, r.Source.Source, r.Source.Key)
	if err != nil {
		return domain.Request{}, false, err
	}
	return existing, false, nil
}

// GetRequest returns a request in ws.
func (s *WorkStore) GetRequest(ctx context.Context, ws domain.WorkspaceID, id domain.RequestID) (domain.Request, error) {
	r, err := scanRequest(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+requestCols+` FROM requests WHERE workspace_id = $1 AND id = $2`, ws, id))
	if err != nil {
		return domain.Request{}, workErr("get request", err)
	}
	return r, nil
}

// RequestBySource returns the request for a source key.
func (s *WorkStore) RequestBySource(ctx context.Context, ws domain.WorkspaceID, source domain.Source, key string) (domain.Request, error) {
	r, err := scanRequest(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+requestCols+` FROM requests WHERE workspace_id = $1 AND source = $2 AND source_key = $3`,
		ws, string(source), key))
	if err != nil {
		return domain.Request{}, workErr("request by source", err)
	}
	return r, nil
}
