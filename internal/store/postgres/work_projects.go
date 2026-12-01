package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/muniperez/munibot/internal/domain"
)

const projectCols = `id, workspace_id, owner_id, name, repository_id, repository_owner, repository_name,
	installation_id, base_ref, checks, approval_policy, gate_timeout_ns, protected_path_opt_ins,
	extra_protected_paths, created_at, updated_at`

func projectArgs(p domain.Project) ([]any, error) {
	checks := p.Checks
	if checks == nil {
		checks = []domain.Check{}
	}
	cj, err := marshalJSON(checks)
	if err != nil {
		return nil, err
	}
	policy := p.Policy.Approval
	if policy == "" {
		policy = domain.DefaultApprovalPolicy
	}
	return []any{p.ID, p.WorkspaceID, p.OwnerID, p.Name, p.Repository.ID, p.Repository.Owner, p.Repository.Name,
		p.Repository.InstallationID, p.BaseRef, cj, string(policy), int64(p.Policy.GateTimeout),
		nonNil(p.ProtectedPathOptIns), nonNil(p.ExtraProtectedPaths), p.CreatedAt.UTC(), p.UpdatedAt.UTC()}, nil
}

func validateProject(p domain.Project) error {
	if err := checkOwnership(p.Ownership); err != nil {
		return err
	}
	if p.ID.IsZero() || p.Repository.ID == 0 || p.BaseRef == "" {
		return domain.Permanent(domain.KindInvalid, "project_incomplete", "project requires id, repository and base ref", nil)
	}
	if _, err := domain.ParseApprovalPolicy(string(p.Policy.Approval)); err != nil {
		return err
	}
	return nil
}

func scanProject(row rowScanner) (domain.Project, error) {
	var (
		p      domain.Project
		checks []byte
		policy string
		gateNs int64
	)
	err := row.Scan(&p.ID, &p.WorkspaceID, &p.OwnerID, &p.Name, &p.Repository.ID, &p.Repository.Owner,
		&p.Repository.Name, &p.Repository.InstallationID, &p.BaseRef, &checks, &policy, &gateNs,
		&p.ProtectedPathOptIns, &p.ExtraProtectedPaths, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return domain.Project{}, err
	}
	if err := json.Unmarshal(checks, &p.Checks); err != nil {
		return domain.Project{}, fmt.Errorf("unmarshal project checks: %w", err)
	}
	if len(p.Checks) == 0 {
		p.Checks = nil
	}
	p.Policy = domain.PolicySnapshot{Approval: domain.ApprovalPolicy(policy), GateTimeout: durationNs(gateNs)}
	p.ProtectedPathOptIns = nilIfEmpty(p.ProtectedPathOptIns)
	p.ExtraProtectedPaths = nilIfEmpty(p.ExtraProtectedPaths)
	p.CreatedAt, p.UpdatedAt = utc(p.CreatedAt), utc(p.UpdatedAt)
	return p, nil
}

// CreateProject inserts p. A duplicate ID or repository in the workspace
// returns domain.ErrConflict.
func (s *WorkStore) CreateProject(ctx context.Context, p domain.Project) error {
	if err := validateProject(p); err != nil {
		return err
	}
	args, err := projectArgs(p)
	if err != nil {
		return err
	}
	_, err = s.db.Querier(ctx).Exec(ctx, `INSERT INTO projects (`+projectCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`, args...)
	return workErr("create project", err)
}

// GetProject returns a project in ws.
func (s *WorkStore) GetProject(ctx context.Context, ws domain.WorkspaceID, id domain.ProjectID) (domain.Project, error) {
	p, err := scanProject(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+projectCols+` FROM projects WHERE workspace_id = $1 AND id = $2`, ws, id))
	if err != nil {
		return domain.Project{}, workErr("get project", err)
	}
	return p, nil
}

// ListProjects lists the workspace's projects by name.
func (s *WorkStore) ListProjects(ctx context.Context, ws domain.WorkspaceID) ([]domain.Project, error) {
	rows, err := s.db.Querier(ctx).Query(ctx,
		`SELECT `+projectCols+` FROM projects WHERE workspace_id = $1 ORDER BY name, id`, ws)
	if err != nil {
		return nil, workErr("list projects", err)
	}
	defer rows.Close()
	var out []domain.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, workErr("scan project", err)
		}
		out = append(out, p)
	}
	return out, workErr("list projects", rows.Err())
}

// ProjectByRepository finds the workspace's project for a GitHub repository ID.
func (s *WorkStore) ProjectByRepository(ctx context.Context, ws domain.WorkspaceID, repositoryID int64) (domain.Project, error) {
	p, err := scanProject(s.db.Querier(ctx).QueryRow(ctx,
		`SELECT `+projectCols+` FROM projects WHERE workspace_id = $1 AND repository_id = $2`, ws, repositoryID))
	if err != nil {
		return domain.Project{}, workErr("project by repository", err)
	}
	return p, nil
}

// UpdateProject replaces p's mutable configuration. Ownership and creation
// time are immutable.
func (s *WorkStore) UpdateProject(ctx context.Context, p domain.Project) error {
	if err := validateProject(p); err != nil {
		return err
	}
	args, err := projectArgs(p)
	if err != nil {
		return err
	}
	tag, err := s.db.Querier(ctx).Exec(ctx, `UPDATE projects SET name=$3, repository_id=$4,
		repository_owner=$5, repository_name=$6, installation_id=$7, base_ref=$8, checks=$9,
		approval_policy=$10, gate_timeout_ns=$11, protected_path_opt_ins=$12, extra_protected_paths=$13,
		updated_at=$14 WHERE workspace_id = $1 AND id = $2`,
		p.WorkspaceID, p.ID, p.Name, p.Repository.ID, p.Repository.Owner, p.Repository.Name,
		p.Repository.InstallationID, p.BaseRef, args[9], args[10], args[11], args[12], args[13], p.UpdatedAt.UTC())
	if err != nil {
		return workErr("update project", err)
	}
	if tag.RowsAffected() == 0 {
		return errNotFound()
	}
	return nil
}
