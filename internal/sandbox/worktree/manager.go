package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// BranchPrefix is required on every branch the manager creates.
const BranchPrefix = "munibot/"

var namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Config configures a Manager.
type Config struct {
	// Root is the directory holding mirrors, worktrees and metadata.
	Root string
	// RemoteURL returns the fetch URL for a repository, without credentials.
	// Defaults to https://github.com/<owner>/<name>.git.
	RemoteURL func(domain.Repository) string
	// Token returns an installation token for the repository, or "" for
	// anonymous access. It may be nil.
	Token func(ctx context.Context, repo domain.Repository) (string, error)
	// GitPath is the git executable; defaults to "git".
	GitPath string
	Logger  *slog.Logger
}

// Manager implements ports.WorktreeManager.
type Manager struct {
	cfg   Config
	log   *slog.Logger
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var _ ports.WorktreeManager = (*Manager)(nil)

// New returns a Manager rooted at cfg.Root.
func New(cfg Config) (*Manager, error) {
	if cfg.Root == "" {
		return nil, domain.Permanent(domain.KindInvalid, "worktree_root", "worktree root is required", nil)
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve worktree root: %w", err)
	}
	cfg.Root = root
	if cfg.GitPath == "" {
		cfg.GitPath = "git"
	}
	if cfg.RemoteURL == nil {
		cfg.RemoteURL = func(r domain.Repository) string {
			return "https://github.com/" + r.FullName() + ".git"
		}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Manager{cfg: cfg, log: log, locks: map[string]*sync.Mutex{}}, nil
}

// record is the persisted attribution of a worktree.
type record struct {
	ID          string            `json:"id"`
	Worktree    recordWorktree    `json:"worktree"`
	Repository  domain.Repository `json:"repository"`
	StartSHA    string            `json:"start_sha"`
	PreservedAs string            `json:"preserved_patch_sha256,omitempty"`
}

type recordWorktree struct {
	WorkspaceID string `json:"workspace_id"`
	JobID       string `json:"job_id"`
	SubtaskID   string `json:"subtask_id"`
	RunID       string `json:"run_id"`
	Path        string `json:"path"`
	Branch      string `json:"branch"`
}

func (m *Manager) repoLock(repo domain.Repository) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := repo.FullName()
	l, ok := m.locks[k]
	if !ok {
		l = &sync.Mutex{}
		m.locks[k] = l
	}
	return l
}

func validateRepo(repo domain.Repository) error {
	for _, p := range []string{repo.Owner, repo.Name} {
		if !namePattern.MatchString(p) || p == "." || p == ".." {
			return domain.Permanent(domain.KindInvalid, "repository", "invalid repository owner or name", nil)
		}
	}
	return nil
}

func (m *Manager) mirrorPath(repo domain.Repository) string {
	return filepath.Join(m.cfg.Root, "mirrors", repo.Owner, repo.Name+".git")
}

// FetchBase updates the mirror and resolves ref to a commit SHA.
func (m *Manager) FetchBase(ctx context.Context, repo domain.Repository, ref string) (string, error) {
	if err := validateRepo(repo); err != nil {
		return "", err
	}
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", domain.Permanent(domain.KindInvalid, "ref", "invalid ref", nil)
	}
	l := m.repoLock(repo)
	l.Lock()
	defer l.Unlock()

	mirror := m.mirrorPath(repo)
	token := ""
	if m.cfg.Token != nil {
		t, err := m.cfg.Token(ctx, repo)
		if err != nil {
			return "", fmt.Errorf("get installation token: %w", err)
		}
		token = t
	}
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(mirror), 0o750); err != nil {
			return "", fmt.Errorf("create mirror dir: %w", err)
		}
		if _, err := m.git(ctx, "", nil, "init", "--bare", "--quiet", mirror); err != nil {
			return "", err
		}
		if _, err := m.git(ctx, mirror, nil, "config", "gc.auto", "0"); err != nil {
			return "", err
		}
	}
	fetchArgs := []string{
		"fetch", "--quiet", "--prune", "--tags", "--force", m.cfg.RemoteURL(repo),
		"+refs/heads/*:refs/remotes/origin/*",
	}
	if _, err := m.git(ctx, mirror, authEnv(token), fetchArgs...); err != nil {
		return "", redactErr(err, token)
	}
	for _, cand := range []string{"refs/remotes/origin/" + ref, "refs/tags/" + ref, ref} {
		if sha, err := m.revParse(ctx, mirror, cand); err == nil {
			return sha, nil
		}
	}
	return "", domain.Permanent(domain.KindNotFound, "ref_not_found", "ref not found in "+repo.FullName(), nil)
}

// CreateWorktree creates (or returns the existing) worktree for spec.
func (m *Manager) CreateWorktree(ctx context.Context, spec ports.WorktreeSpec) (ports.Worktree, error) {
	if err := validateRepo(spec.Repository); err != nil {
		return ports.Worktree{}, err
	}
	branch := strings.TrimPrefix(spec.Branch, "refs/heads/")
	if !strings.HasPrefix(branch, BranchPrefix) || m.checkRefFormat(ctx, "refs/heads/"+branch) != nil {
		return ports.Worktree{}, domain.Permanent(domain.KindInvalid, "branch", "branch must be a valid "+BranchPrefix+"* name", nil)
	}
	if spec.StartSHA == "" || strings.HasPrefix(spec.StartSHA, "-") {
		return ports.Worktree{}, domain.Permanent(domain.KindInvalid, "start_sha", "start SHA is required", nil)
	}
	if spec.Owner.WorkspaceID.IsZero() || spec.Owner.JobID.IsZero() {
		return ports.Worktree{}, domain.Permanent(domain.KindInvalid, "owner", "worktree owner must name a workspace and job", nil)
	}
	l := m.repoLock(spec.Repository)
	l.Lock()
	defer l.Unlock()

	id := worktreeID(spec.Owner, spec.Repository, branch)
	path := filepath.Join(m.cfg.Root, "worktrees", id)
	mirror := m.mirrorPath(spec.Repository)

	if rec, err := m.readRecord(id); err == nil {
		if _, serr := os.Stat(path); serr == nil {
			return m.toWorktree(ctx, rec)
		}
		// Record without checkout: drop stale admin state and recreate.
		_, _ = m.git(ctx, mirror, nil, "worktree", "prune")
	} else if !errors.Is(err, os.ErrNotExist) {
		return ports.Worktree{}, err
	}
	if _, err := os.Stat(path); err == nil {
		return ports.Worktree{}, domain.Permanent(domain.KindConflict, "worktree_unrecorded", "worktree path exists without attribution", nil)
	}
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err != nil {
		return ports.Worktree{}, domain.Permanent(domain.KindFailedPrecondition, "mirror_missing", "mirror has not been fetched", nil)
	}
	sha, err := m.revParse(ctx, mirror, spec.StartSHA)
	if err != nil {
		return ports.Worktree{}, domain.Permanent(domain.KindNotFound, "start_sha", "start commit not found in mirror", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return ports.Worktree{}, fmt.Errorf("create worktrees dir: %w", err)
	}
	args := []string{"worktree", "add", "--quiet", "-b", branch, path, sha}
	if _, err := m.revParse(ctx, mirror, "refs/heads/"+branch); err == nil {
		// Branch survives from an earlier attempt; resume from its durable state.
		args = []string{"worktree", "add", "--quiet", path, branch}
	}
	if _, err := m.git(ctx, mirror, nil, args...); err != nil {
		return ports.Worktree{}, domain.Permanent(domain.KindConflict, "worktree_add", "git worktree add failed", err)
	}
	rec := record{
		ID: id, Repository: spec.Repository, StartSHA: sha,
		Worktree: recordWorktree{
			WorkspaceID: spec.Owner.WorkspaceID.String(), JobID: spec.Owner.JobID.String(),
			SubtaskID: spec.Owner.SubtaskID.String(), RunID: spec.Owner.RunID.String(),
			Path: path, Branch: branch,
		},
	}
	if err := m.writeRecord(rec); err != nil {
		_, _ = m.git(ctx, mirror, nil, "worktree", "remove", "--force", path)
		return ports.Worktree{}, err
	}
	m.log.Info("worktree created", "repo", spec.Repository.FullName(), "branch", branch, "path", path)
	return m.toWorktree(ctx, rec)
}

// PreserveChanges saves uncommitted and untracked changes of the worktree at
// path as a patch under Root/preserved and records it so a later
// RemoveWorktree without force succeeds. It returns the patch path, or ""
// when the worktree is clean. The worktree's index is not modified.
func (m *Manager) PreserveChanges(ctx context.Context, path string) (string, error) {
	rec, err := m.recordForPath(path)
	if err != nil {
		return "", err
	}
	l := m.repoLock(rec.Repository)
	l.Lock()
	defer l.Unlock()

	patch, err := m.snapshotPatch(ctx, rec)
	if err != nil {
		return "", err
	}
	if len(patch) == 0 {
		return "", nil
	}
	dir := filepath.Join(m.cfg.Root, "preserved", rec.ID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create preserved dir: %w", err)
	}
	out := filepath.Join(dir, "changes.patch")
	if err := os.WriteFile(out, patch, 0o600); err != nil {
		return "", fmt.Errorf("write patch: %w", err)
	}
	rec.PreservedAs = hashHex(patch)
	if err := m.writeRecord(rec); err != nil {
		return "", err
	}
	return out, nil
}

// RemoveWorktree removes an attributed worktree. It refuses with
// domain.ErrFailedPrecondition when the checkout has changes that have not
// been preserved, unless force is set. The task branch is left in the mirror.
func (m *Manager) RemoveWorktree(ctx context.Context, path string, force bool) error {
	rec, err := m.recordForPath(path)
	if err != nil {
		return err
	}
	l := m.repoLock(rec.Repository)
	l.Lock()
	defer l.Unlock()

	mirror := m.mirrorPath(rec.Repository)
	if _, serr := os.Stat(rec.Worktree.Path); serr == nil && !force {
		patch, err := m.snapshotPatch(ctx, rec)
		if err != nil {
			return err
		}
		if len(patch) > 0 && hashHex(patch) != rec.PreservedAs {
			return domain.Permanent(domain.KindFailedPrecondition, "unpreserved_changes",
				"worktree has unpreserved changes", nil)
		}
	}
	if _, err := os.Stat(rec.Worktree.Path); err == nil {
		if _, err := m.git(ctx, mirror, nil, "worktree", "remove", "--force", rec.Worktree.Path); err != nil {
			return fmt.Errorf("remove worktree: %w", err)
		}
	}
	_, _ = m.git(ctx, mirror, nil, "worktree", "prune")
	if err := os.Remove(m.recordPath(rec.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove worktree record: %w", err)
	}
	m.log.Info("worktree removed", "path", rec.Worktree.Path, "forced", force)
	return nil
}

// ListWorktrees lists attributed worktrees, ordered by path.
func (m *Manager) ListWorktrees(ctx context.Context) ([]ports.Worktree, error) {
	entries, err := os.ReadDir(filepath.Join(m.cfg.Root, "meta"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list worktree records: %w", err)
	}
	var out []ports.Worktree
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		rec, err := m.readRecord(id)
		if err != nil {
			return nil, err
		}
		wt, err := m.toWorktree(ctx, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, wt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ResolveRef returns the commit SHA of a local ref in the mirror.
func (m *Manager) ResolveRef(ctx context.Context, repo domain.Repository, ref string) (string, error) {
	if err := validateRepo(repo); err != nil {
		return "", err
	}
	full, err := m.fullRef(ctx, ref)
	if err != nil {
		return "", err
	}
	sha, err := m.revParse(ctx, m.mirrorPath(repo), full)
	if err != nil {
		return "", domain.Permanent(domain.KindNotFound, "ref_not_found", "ref not found", err)
	}
	return sha, nil
}

// UpdateRef moves a local ref from expectedOld to newSHA atomically; an empty
// expectedOld requires the ref not to exist. A mismatch returns domain.ErrConflict.
func (m *Manager) UpdateRef(ctx context.Context, repo domain.Repository, ref, expectedOld, newSHA string) error {
	if err := validateRepo(repo); err != nil {
		return err
	}
	full, err := m.fullRef(ctx, ref)
	if err != nil {
		return err
	}
	if newSHA == "" || strings.HasPrefix(newSHA, "-") || strings.HasPrefix(expectedOld, "-") {
		return domain.Permanent(domain.KindInvalid, "sha", "invalid SHA", nil)
	}
	l := m.repoLock(repo)
	l.Lock()
	defer l.Unlock()
	mirror := m.mirrorPath(repo)
	if _, err := m.revParse(ctx, mirror, newSHA); err != nil {
		return domain.Permanent(domain.KindNotFound, "sha_not_found", "commit not found in mirror", err)
	}
	if _, err := m.git(ctx, mirror, nil, "update-ref", full, newSHA, expectedOld); err != nil {
		return domain.Permanent(domain.KindConflict, "ref_conflict", "ref update rejected", err)
	}
	return nil
}

func (m *Manager) fullRef(ctx context.Context, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", domain.Permanent(domain.KindInvalid, "ref", "invalid ref", nil)
	}
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + ref
	}
	if err := m.checkRefFormat(ctx, ref); err != nil {
		return "", domain.Permanent(domain.KindInvalid, "ref", "invalid ref", err)
	}
	return ref, nil
}

func (m *Manager) checkRefFormat(ctx context.Context, ref string) error {
	_, err := m.git(ctx, "", nil, "check-ref-format", ref)
	return err
}

func (m *Manager) revParse(ctx context.Context, dir, rev string) (string, error) {
	out, err := m.git(ctx, dir, nil, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// snapshotPatch renders all changes relative to HEAD, including untracked
// files, using a throwaway index so the worktree is left untouched.
func (m *Manager) snapshotPatch(ctx context.Context, rec record) ([]byte, error) {
	if _, err := os.Stat(rec.Worktree.Path); err != nil {
		return nil, nil
	}
	dir, err := os.MkdirTemp(filepath.Join(m.cfg.Root), ".snapshot-*")
	if err != nil {
		return nil, fmt.Errorf("create snapshot dir: %w", err)
	}
	defer os.RemoveAll(dir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	wt := rec.Worktree.Path
	if _, err := m.git(ctx, wt, env, "read-tree", "HEAD"); err != nil {
		return nil, err
	}
	if _, err := m.git(ctx, wt, env, "add", "-A", "--", "."); err != nil {
		return nil, err
	}
	out, err := m.git(ctx, wt, env, "diff", "--cached", "--binary", "--no-color", "HEAD")
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

func (m *Manager) toWorktree(ctx context.Context, rec record) (ports.Worktree, error) {
	owner := ports.ResourceOwner{}
	var err error
	if owner.WorkspaceID, err = domain.ParseID[domain.WorkspaceID](rec.Worktree.WorkspaceID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.JobID, err = domain.ParseID[domain.JobID](rec.Worktree.JobID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.SubtaskID, err = domain.ParseID[domain.SubtaskID](rec.Worktree.SubtaskID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.RunID, err = domain.ParseID[domain.RunID](rec.Worktree.RunID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	head := rec.StartSHA
	if sha, err := m.revParse(ctx, rec.Worktree.Path, "HEAD"); err == nil {
		head = sha
	}
	return ports.Worktree{Owner: owner, Path: rec.Worktree.Path, Branch: rec.Worktree.Branch, HeadSHA: head}, nil
}

func (m *Manager) recordForPath(path string) (record, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return record{}, fmt.Errorf("resolve path: %w", err)
	}
	wtDir := filepath.Join(m.cfg.Root, "worktrees")
	if filepath.Dir(abs) != wtDir {
		return record{}, domain.Permanent(domain.KindNotFound, "worktree_unrecorded", "path is not a managed worktree", nil)
	}
	rec, err := m.readRecord(filepath.Base(abs))
	if errors.Is(err, os.ErrNotExist) {
		return record{}, domain.Permanent(domain.KindNotFound, "worktree_unrecorded", "worktree is not recorded", nil)
	}
	return rec, err
}

func (m *Manager) recordPath(id string) string {
	return filepath.Join(m.cfg.Root, "meta", id+".json")
}

func (m *Manager) readRecord(id string) (record, error) {
	b, err := os.ReadFile(m.recordPath(id))
	if err != nil {
		return record{}, fmt.Errorf("read worktree record: %w", err)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		return record{}, fmt.Errorf("decode worktree record %s: %w", id, err)
	}
	return rec, nil
}

func (m *Manager) writeRecord(rec record) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("encode worktree record: %w", err)
	}
	dir := filepath.Join(m.cfg.Root, "meta")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create meta dir: %w", err)
	}
	tmp := m.recordPath(rec.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("write worktree record: %w", err)
	}
	if err := os.Rename(tmp, m.recordPath(rec.ID)); err != nil {
		return fmt.Errorf("commit worktree record: %w", err)
	}
	return nil
}

func worktreeID(o ports.ResourceOwner, repo domain.Repository, branch string) string {
	h := sha256.New()
	for _, p := range []string{o.WorkspaceID.String(), o.JobID.String(), o.SubtaskID.String(), o.RunID.String(), repo.FullName(), branch} {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func hashHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// authEnv passes the token through git's environment-based config so it is
// never part of argv, remote URLs or on-disk config.
func authEnv(token string) []string {
	if token == "" {
		return nil
	}
	cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + cred,
	}
}

type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", e.args[0], e.err, strings.TrimSpace(e.stderr))
}
func (e *gitError) Unwrap() error { return e.err }

func (m *Manager) git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, m.cfg.GitPath, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
	if strings.HasSuffix(dir, ".git") {
		// Explicit GIT_DIR keeps bare mirrors usable when safe.bareRepository=explicit.
		cmd.Env = append(cmd.Env, "GIT_DIR="+dir)
	}
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &gitError{args: args, stderr: stderr.String(), err: err}
	}
	return stdout.String(), nil
}

// redactErr strips token material from a git error.
func redactErr(err error, token string) error {
	var ge *gitError
	if token == "" || !errors.As(err, &ge) {
		return err
	}
	cred := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	ge.stderr = strings.ReplaceAll(strings.ReplaceAll(ge.stderr, token, "***"), cred, "***")
	return domain.Transient(domain.KindUnavailable, "fetch_failed", "git fetch failed", ge)
}
