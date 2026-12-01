package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Compile-time checks that WorkStore implements the work ports.
var (
	_ ports.ProjectRepository     = (*WorkStore)(nil)
	_ ports.RequestRepository     = (*WorkStore)(nil)
	_ ports.JobRepository         = (*WorkStore)(nil)
	_ ports.PlanRepository        = (*WorkStore)(nil)
	_ ports.SubtaskRepository     = (*WorkStore)(nil)
	_ ports.RunRepository         = (*WorkStore)(nil)
	_ ports.WorkerEventRepository = (*WorkStore)(nil)
	_ ports.ArtifactRepository    = (*WorkStore)(nil)
	_ ports.DeliveryRepository    = (*WorkStore)(nil)
)

// FenceVerifier checks, inside the writer's transaction, that f's lease is
// unexpired at database time and still holds f's token. It returns a
// domain.ErrConflict error with code "lease_lost" otherwise. Implementations
// must lock the lease row first and judge expiry afterwards, so a renewal or
// takeover cannot slip in before the guarded write commits.
type FenceVerifier func(ctx context.Context, q Querier, f domain.Fence) error

// LeaseTableFenceVerifier is the default FenceVerifier. It locks the
// orch_leases row (FOR SHARE) and then compares the token, release state and
// expiry at database time. Tokens increase on every acquisition, so a
// matching key and token identify one holder's acquisition.
func LeaseTableFenceVerifier(ctx context.Context, q Querier, f domain.Fence) error {
	var token int64
	var live bool
	err := q.QueryRow(ctx, `
		SELECT token FROM orch_leases
		WHERE workspace_id = $1 AND kind = $2 AND id = $3
		FOR SHARE`, f.Key.WorkspaceID, f.Key.Kind, f.Key.ID).Scan(&token)
	if errors.Is(err, pgx.ErrNoRows) {
		return errLeaseLost()
	}
	if err != nil {
		return fmt.Errorf("lock lease: %w", err)
	}
	err = q.QueryRow(ctx, `
		SELECT released_at IS NULL AND expires_at > clock_timestamp() FROM orch_leases
		WHERE workspace_id = $1 AND kind = $2 AND id = $3`,
		f.Key.WorkspaceID, f.Key.Kind, f.Key.ID).Scan(&live)
	if err != nil {
		return fmt.Errorf("verify lease fence: %w", err)
	}
	if !live || token != f.Token {
		return errLeaseLost()
	}
	return nil
}

// WorkOption configures a WorkStore.
type WorkOption func(*WorkStore)

// WithFenceVerifier replaces the default lease-table fence check.
func WithFenceVerifier(v FenceVerifier) WorkOption {
	return func(s *WorkStore) { s.verifyFence = v }
}

// WorkStore implements the work repositories (projects, requests, jobs,
// plans, subtasks, runs, worker events, artifacts and deliveries) on
// Postgres. Methods join an ambient transaction from DB.WithTx.
type WorkStore struct {
	db          *DB
	verifyFence FenceVerifier
}

// NewWorkStore returns the work repositories backed by db.
func NewWorkStore(db *DB, opts ...WorkOption) *WorkStore {
	s := &WorkStore{db: db, verifyFence: LeaseTableFenceVerifier}
	for _, o := range opts {
		o(s)
	}
	return s
}

func errNotFound() error { return domain.Permanent(domain.KindNotFound, "not_found", "not found", nil) }

func errConflict(code, msg string) error {
	return domain.Permanent(domain.KindConflict, code, msg, nil)
}

func errLeaseLost() error { return errConflict("lease_lost", "lease expired or taken over") }

func errPrecondition(code, msg string) error {
	return domain.Permanent(domain.KindFailedPrecondition, code, msg, nil)
}

// mapErr translates pgx errors into domain errors, wrapping with op.
func workErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound()
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return domain.Permanent(domain.KindConflict, "already_exists", "record already exists", err)
		case "23503":
			return domain.Permanent(domain.KindInvalid, "unknown_reference", "referenced record does not exist in this workspace", err)
		case "23514", "22001":
			return domain.Permanent(domain.KindInvalid, "constraint_violation", "value violates a storage constraint", err)
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// fenceTarget is a lease key (kind and resource ID) that may authorise a write.
type fenceTarget struct{ kind, id string }

// requireFence rejects a missing fence, a fence for any resource other than
// one of the allowed targets, and a fence whose lease is not live.
func (s *WorkStore) requireFence(ctx context.Context, q Querier, ws domain.WorkspaceID, f domain.Fence, allowed ...fenceTarget) error {
	if f.IsZero() {
		return domain.Permanent(domain.KindInvalid, "fence_required", "a lease fence is required", nil)
	}
	if f.Key.WorkspaceID != ws {
		return errLeaseLost()
	}
	for _, a := range allowed {
		if f.Key.Kind == a.kind && f.Key.ID == a.id {
			return s.verifyFence(ctx, q, f)
		}
	}
	return errLeaseLost()
}

// advance rejects an update that does not raise the version.
func advance(next, expected int64) error {
	if next <= expected {
		return domain.Permanent(domain.KindInvalid, "version_not_advanced", "updated record must advance its version", nil)
	}
	return nil
}

// clean removes NUL bytes and invalid UTF-8, which Postgres rejects, and
// truncates to n bytes.
func clean(s string, n int) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
	return truncate(s, n)
}

func checkOwnership(o domain.Ownership) error { return o.Validate() }

type rowScanner interface{ Scan(dest ...any) error }

// timePtr maps the zero time to NULL.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func timeVal(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return p.UTC()
}

func utc(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

func marshalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}
	return b, nil
}

// optJSON returns NULL for a nil pointer.
func optJSON[T any](p *T) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	return marshalJSON(p)
}

func unmarshalOpt[T any](b []byte) (*T, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("unmarshal json: %w", err)
	}
	return &v, nil
}

func attrsJSON(m map[string]string) ([]byte, error) {
	if m == nil {
		m = map[string]string{}
	}
	return marshalJSON(m)
}

func attrsFromJSON(b []byte) (map[string]string, error) {
	var m map[string]string
	if len(b) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("unmarshal attributes: %w", err)
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}

func durationNs(n int64) time.Duration { return time.Duration(n) }

func unmarshalInto(b []byte, v any) error {
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("unmarshal json: %w", err)
	}
	return nil
}
