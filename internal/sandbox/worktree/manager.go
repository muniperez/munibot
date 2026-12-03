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
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/sandbox/launchguard"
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
	// AllowLocalRemotes permits file paths and file:// remotes. Intended for
	// tests; production remotes must be https.
	AllowLocalRemotes bool
	// GitPath is the git executable; defaults to "git".
	GitPath string
	Logger  *slog.Logger
}

// Manager implements ports.WorktreeManager.
type Manager struct {
	cfg   Config
	log   *slog.Logger
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
	// onGit, when set (tests), observes every git invocation before it runs.
	onGit func(dir string, args []string)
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
	return &Manager{cfg: cfg, log: log, locks: map[int64]*sync.Mutex{}}, nil
}

// record is the persisted attribution of a worktree.
type record struct {
	ID          string            `json:"id"`
	Worktree    recordWorktree    `json:"worktree"`
	Repository  domain.Repository `json:"repository"`
	StartSHA    string            `json:"start_sha"`
	PreservedAs string            `json:"preserved_patch_sha256,omitempty"`
	// Creating is set before `git worktree add` and cleared once it succeeds,
	// so a crash in between leaves an attributed record to reconcile.
	Creating bool `json:"creating,omitempty"`
	// Tainted is set when the worker-writable <wt>/.git pointer failed
	// verification. Host git operations on a tainted worktree fail closed.
	Tainted bool `json:"tainted,omitempty"`
	// EvidencePending means the taint was recorded but its evidence has not
	// been saved yet; the checkout must not be deleted until it is.
	EvidencePending bool `json:"evidence_pending,omitempty"`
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
	k := repo.ID
	l, ok := m.locks[k]
	if !ok {
		l = &sync.Mutex{}
		m.locks[k] = l
	}
	return l
}

func validateRepo(repo domain.Repository) error {
	// The numeric ID keys mirrors and locks: names are case-insensitive on
	// GitHub and change on rename, so they must not select filesystem paths.
	if repo.ID <= 0 {
		return domain.Permanent(domain.KindInvalid, "repository", "repository ID is required", nil)
	}
	for _, p := range []string{repo.Owner, repo.Name} {
		if !namePattern.MatchString(p) || p == "." || p == ".." {
			return domain.Permanent(domain.KindInvalid, "repository", "invalid repository owner or name", nil)
		}
	}
	return nil
}

// MirrorPath returns the absolute path of repo's bare mirror under Root.
// The mirror exists only after FetchBase.
func (m *Manager) MirrorPath(repo domain.Repository) (string, error) {
	if err := validateRepo(repo); err != nil {
		return "", err
	}
	return m.mirrorPath(repo), nil
}

func (m *Manager) mirrorPath(repo domain.Repository) string {
	return filepath.Join(m.cfg.Root, "mirrors", strconv.FormatInt(repo.ID, 10)+".git")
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
	remote := m.cfg.RemoteURL(repo)
	if err := m.validateRemote(remote); err != nil {
		return "", err
	}
	fetchArgs := []string{
		"fetch", "--quiet", "--prune", "--tags", "--force", "--no-recurse-submodules", "--",
		remote, "+refs/heads/*:refs/remotes/origin/*",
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

	rec, err := m.readRecord(id)
	switch {
	case err == nil && !rec.Creating:
		if _, serr := os.Stat(path); serr == nil {
			return m.toWorktree(ctx, rec)
		}
		// Record without checkout: drop stale admin state and recreate.
		_, _ = m.git(ctx, mirror, nil, "worktree", "prune")
	case err == nil:
		// An earlier attempt crashed mid-create. Nothing can have used the
		// checkout yet, and the path is attributed, so discard it.
		if err := m.discardCheckout(ctx, mirror, path); err != nil {
			return ports.Worktree{}, err
		}
	case !errors.Is(err, os.ErrNotExist):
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
	rec = record{
		ID: id, Repository: spec.Repository, StartSHA: sha,
		Worktree: recordWorktree{
			WorkspaceID: spec.Owner.WorkspaceID.String(), JobID: spec.Owner.JobID.String(),
			SubtaskID: spec.Owner.SubtaskID.String(), RunID: spec.Owner.RunID.String(),
			Path: path, Branch: branch,
		},
		Creating: true,
	}
	if err := m.writeRecord(rec); err != nil {
		return ports.Worktree{}, err
	}
	args := []string{"worktree", "add", "--quiet", "-b", branch, path, sha}
	if _, err := m.revParse(ctx, mirror, "refs/heads/"+branch); err == nil {
		// Branch survives from an earlier attempt; resume from its durable state.
		args = []string{"worktree", "add", "--quiet", path, branch}
	}
	if err := launchguard.Check(ctx); err != nil {
		_ = os.Remove(m.recordPath(id))
		return ports.Worktree{}, err
	}
	if _, err := m.git(ctx, mirror, nil, args...); err != nil {
		_ = m.discardCheckout(ctx, mirror, path)
		_ = os.Remove(m.recordPath(id))
		return ports.Worktree{}, domain.Permanent(domain.KindConflict, "worktree_add", "git worktree add failed", err)
	}
	rec.Creating = false
	if err := m.writeRecord(rec); err != nil {
		return ports.Worktree{}, err
	}
	m.log.Info("worktree created", "repo_id", spec.Repository.ID, "branch", branch, "path", path)
	return m.toWorktree(ctx, rec)
}

// PreserveChanges saves the worktree's staged changes and its unstaged and
// untracked changes as separate patches (staged.patch, unstaged.patch) under
// Root/preserved/<id> and records them so a later RemoveWorktree without
// force succeeds. It returns that directory, or "" when the worktree is
// clean. The worktree's own index and files are not modified.
func (m *Manager) PreserveChanges(ctx context.Context, path string) (string, error) {
	rec, err := m.recordForPath(path)
	if err != nil {
		return "", err
	}
	l := m.repoLock(rec.Repository)
	l.Lock()
	defer l.Unlock()
	if rec, err = m.readRecord(rec.ID); err != nil {
		return "", err
	}

	snap, err := m.snapshot(ctx, rec)
	if err != nil {
		return "", err
	}
	if snap.empty() {
		return "", nil
	}
	dir := filepath.Join(m.cfg.Root, "preserved", rec.ID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create preserved dir: %w", err)
	}
	for name, b := range map[string][]byte{"staged.patch": snap.staged, "unstaged.patch": snap.unstaged} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			return "", fmt.Errorf("write %s: %w", name, err)
		}
	}
	rec.PreservedAs = snap.hash()
	if err := m.writeRecord(rec); err != nil {
		return "", err
	}
	return dir, nil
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
	if rec, err = m.readRecord(rec.ID); err != nil {
		return err
	}

	mirror := m.mirrorPath(rec.Repository)
	if _, serr := os.Lstat(rec.Worktree.Path); serr == nil {
		// Verify (and record any taint) before touching the checkout.
		verr := m.verifyDotGit(rec)
		if verr != nil && !isTaintErr(verr) {
			// Evidence could not be saved: keep the checkout for retry.
			return verr
		}
		if !force {
			if verr != nil {
				return verr
			}
			snap, err := m.snapshot(ctx, rec)
			if err != nil {
				return err
			}
			if !snap.empty() && snap.hash() != rec.PreservedAs {
				return domain.Permanent(domain.KindFailedPrecondition, "unpreserved_changes",
					"worktree has unpreserved changes", nil)
			}
		}
		// Never ask git to remove the checkout: it rereads the mutable
		// <wt>/.git. RemoveAll does not follow symlinks.
		if err := os.RemoveAll(rec.Worktree.Path); err != nil {
			return fmt.Errorf("remove worktree: %w", err)
		}
	}
	if err := m.removeAdminDir(rec); err != nil {
		return err
	}
	if _, err := m.git(ctx, mirror, nil, "--git-dir="+mirror, "worktree", "prune"); err != nil {
		return fmt.Errorf("prune worktrees: %w", err)
	}
	if err := os.Remove(m.recordPath(rec.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove worktree record: %w", err)
	}
	m.log.Info("worktree removed", "path", rec.Worktree.Path, "forced", force)
	return nil
}

// removeAdminDir deletes the host-owned <mirror>/worktrees/<id> admin dir,
// refusing to act if it or its parent is a symlink.
func (m *Manager) removeAdminDir(rec record) error {
	admin := m.adminDir(rec)
	for _, p := range []string{filepath.Dir(admin), admin} {
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect worktree admin dir: %w", err)
		}
		if !info.IsDir() {
			return domain.Permanent(domain.KindFailedPrecondition, "admin_dir_invalid", "worktree admin path is not a directory", nil)
		}
	}
	if err := os.RemoveAll(admin); err != nil {
		return fmt.Errorf("remove worktree admin dir: %w", err)
	}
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
		wt, err := m.worktreeInfo(ctx, rec)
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

type snapshot struct{ staged, unstaged []byte }

func (s snapshot) empty() bool { return len(s.staged) == 0 && len(s.unstaged) == 0 }

func (s snapshot) hash() string {
	return hashHex(append(append(append([]byte{}, s.staged...), 0), s.unstaged...))
}

// snapshot renders staged changes (HEAD to index) and unstaged plus untracked
// changes (index to working tree) as separate patches. It works on a copy of
// the index so the worktree is left untouched.
func (m *Manager) snapshot(ctx context.Context, rec record) (snapshot, error) {
	if _, err := os.Lstat(rec.Worktree.Path); err != nil {
		return snapshot{}, nil
	}
	dir, err := os.MkdirTemp(m.cfg.Root, ".snapshot-*")
	if err != nil {
		return snapshot{}, fmt.Errorf("create snapshot dir: %w", err)
	}
	defer os.RemoveAll(dir)

	idx, err := m.gitWT(ctx, rec, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return snapshot{}, err
	}
	data, err := os.ReadFile(strings.TrimSpace(idx))
	if err != nil {
		return snapshot{}, fmt.Errorf("read worktree index: %w", err)
	}
	tmpIdx := filepath.Join(dir, "index")
	if err := os.WriteFile(tmpIdx, data, 0o600); err != nil {
		return snapshot{}, fmt.Errorf("copy index: %w", err)
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIdx}
	diff := []string{"diff", "--binary", "--no-color", "--no-ext-diff", "--no-textconv"}

	indexTree, err := m.gitWT(ctx, rec, env, "write-tree")
	if err != nil {
		return snapshot{}, err
	}
	indexTree = strings.TrimSpace(indexTree)
	staged, err := m.gitWT(ctx, rec, env, append(diff, "HEAD", indexTree)...)
	if err != nil {
		return snapshot{}, err
	}
	if _, err := m.gitWT(ctx, rec, env, "add", "-A", "--", "."); err != nil {
		return snapshot{}, err
	}
	fullTree, err := m.gitWT(ctx, rec, env, "write-tree")
	if err != nil {
		return snapshot{}, err
	}
	unstaged, err := m.gitWT(ctx, rec, env, append(diff, indexTree, strings.TrimSpace(fullTree))...)
	if err != nil {
		return snapshot{}, err
	}
	return snapshot{staged: []byte(staged), unstaged: []byte(unstaged)}, nil
}

// discardCheckout removes an attributed checkout that never became usable.
func (m *Manager) discardCheckout(ctx context.Context, mirror, path string) error {
	if _, err := os.Lstat(path); err == nil {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("discard incomplete worktree: %w", err)
		}
	}
	_, _ = m.git(ctx, mirror, nil, "--git-dir="+mirror, "worktree", "prune")
	return nil
}

func (m *Manager) validateRemote(remote string) error {
	bad := func() error {
		return domain.Permanent(domain.KindInvalid, "remote", "remote URL must be an https URL without credentials", nil)
	}
	if remote == "" || strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, "\x00\n\r") {
		return bad()
	}
	if m.cfg.AllowLocalRemotes && filepath.IsAbs(remote) {
		return nil
	}
	u, err := url.Parse(remote)
	if err != nil || u.Host == "" || u.User != nil {
		return bad()
	}
	if u.Scheme == "https" || (m.cfg.AllowLocalRemotes && u.Scheme == "file") {
		return nil
	}
	return bad()
}

func parseOptionalID[T domain.AnyID](s string) (T, error) {
	var zero T
	if s == "" {
		return zero, nil
	}
	return domain.ParseID[T](s)
}

// toWorktree returns a usable checkout, so it verifies the .git pointer first.
func (m *Manager) toWorktree(ctx context.Context, rec record) (ports.Worktree, error) {
	if err := m.verifyDotGit(rec); err != nil {
		return ports.Worktree{}, err
	}
	return m.worktreeInfo(ctx, rec)
}

// worktreeInfo describes a worktree from host-owned state only.
func (m *Manager) worktreeInfo(ctx context.Context, rec record) (ports.Worktree, error) {
	owner := ports.ResourceOwner{}
	var err error
	if owner.WorkspaceID, err = parseOptionalID[domain.WorkspaceID](rec.Worktree.WorkspaceID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.JobID, err = parseOptionalID[domain.JobID](rec.Worktree.JobID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.SubtaskID, err = parseOptionalID[domain.SubtaskID](rec.Worktree.SubtaskID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	if owner.RunID, err = parseOptionalID[domain.RunID](rec.Worktree.RunID); err != nil {
		return ports.Worktree{}, fmt.Errorf("worktree record %s: %w", rec.ID, err)
	}
	head := rec.StartSHA
	// HEAD comes from the host-owned admin dir, never from <wt>/.git.
	if sha, err := m.revParse(ctx, m.adminDir(rec), "HEAD"); err == nil {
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
	for _, p := range []string{o.WorkspaceID.String(), o.JobID.String(), o.SubtaskID.String(), o.RunID.String(), strconv.FormatInt(repo.ID, 10), branch} {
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

// passEnv lists the only inherited variables. Everything else, notably
// GIT_* (GIT_TRACE*, GIT_CONFIG_*, GIT_EXEC_PATH, ...), is dropped so
// ambient configuration cannot leak credentials or run host code.
var passEnv = []string{
	"PATH", "TMPDIR", "SYSTEMROOT", "SYSTEMDRIVE",
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy",
	"NO_PROXY", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

func (m *Manager) gitEnv() []string {
	env := []string{
		"HOME=" + m.cfg.Root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C",
	}
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (m *Manager) git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	// Hooks, fsmonitor, repo attribute files, credential helpers and every
	// transport except https (and file in tests) are disabled.
	hardening := []string{
		"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=" + os.DevNull, "-c", "credential.helper=",
		"-c", "protocol.allow=never", "-c", "protocol.https.allow=always",
	}
	if m.cfg.AllowLocalRemotes {
		hardening = append(hardening, "-c", "protocol.file.allow=always")
	}
	if m.onGit != nil {
		m.onGit(dir, args)
	}
	cmd := exec.CommandContext(ctx, m.cfg.GitPath, append(hardening, args...)...)
	cmd.Dir = dir
	cmd.Env = m.gitEnv()
	if strings.HasSuffix(dir, ".git") || strings.Contains(dir, string(filepath.Separator)+"worktrees"+string(filepath.Separator)) {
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

// adminDir is the host-owned git admin dir of a linked worktree.
func (m *Manager) adminDir(rec record) string {
	return filepath.Join(m.mirrorPath(rec.Repository), "worktrees", rec.ID)
}

// gitWT runs git against a managed worktree using explicit --git-dir and
// --work-tree derived from manager state. The worker-writable <wt>/.git
// pointer is verified first and never consulted by git.
func (m *Manager) gitWT(ctx context.Context, rec record, env []string, args ...string) (string, error) {
	if err := m.verifyDotGit(rec); err != nil {
		return "", err
	}
	full := append([]string{"--git-dir=" + m.adminDir(rec), "--work-tree=" + rec.Worktree.Path}, args...)
	return m.git(ctx, rec.Worktree.Path, env, full...)
}

// verifyDotGit fails closed unless <wt>/.git is a regular file whose bytes
// are exactly the canonical pointer to the expected admin dir. On failure it
// persists the taint and saves evidence under Root/evidence/<id>.
func (m *Manager) verifyDotGit(rec record) error {
	if rec.Tainted && !rec.EvidencePending {
		return taintedErr()
	}
	data, reason := m.readDotGit(rec)
	if !rec.Tainted && reason == "" && m.canonicalDotGit(rec, data) {
		return nil
	}
	if reason == "" {
		reason = ".git content does not match expected gitdir"
	}
	if err := m.recordTaint(rec, reason, data); err != nil {
		return err
	}
	return taintedErr()
}

func isTaintErr(err error) bool {
	var de *domain.Error
	return errors.As(err, &de) && de.Code == "worktree_tainted"
}

func taintedErr() error {
	return domain.Permanent(domain.KindPermissionDenied, "worktree_tainted",
		"worktree .git pointer was tampered with; host git operations refused", nil)
}

func (m *Manager) canonicalDotGit(rec record, data []byte) bool {
	admin := m.adminDir(rec)
	if string(data) == "gitdir: "+admin+"\n" {
		return true
	}
	// Git records the symlink-resolved path (e.g. /private/var on macOS).
	if real, err := filepath.EvalSymlinks(admin); err == nil {
		return string(data) == "gitdir: "+real+"\n"
	}
	return false
}

// readDotGit opens .git exactly once without following a final symlink or
// blocking on a FIFO, checks the opened file is regular, and reads it in full
// (bounded). A non-empty reason means the pointer is not acceptable; data then
// holds whatever was read from the same descriptor.
func (m *Manager) readDotGit(rec record) (data []byte, reason string) {
	f, err := os.OpenFile(filepath.Join(rec.Worktree.Path, ".git"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "cannot open .git: " + err.Error()
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "cannot stat .git: " + err.Error()
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Sprintf(".git is not a regular file (mode %s)", info.Mode())
	}
	data, err = io.ReadAll(io.LimitReader(f, maxDotGit+1))
	if err != nil {
		return data, "cannot read .git: " + err.Error()
	}
	if len(data) > maxDotGit {
		return data[:maxDotGit], ".git is too large"
	}
	return data, ""
}

const maxDotGit = 4096

func (m *Manager) recordTaint(rec record, reason string, content []byte) error {
	// Persist the taint first so a failed evidence write still leaves the
	// checkout permanently unusable.
	rec.Tainted, rec.EvidencePending = true, true
	if err := m.writeRecord(rec); err != nil {
		return fmt.Errorf("record worktree taint: %w", err)
	}
	dir := filepath.Join(m.cfg.Root, "evidence", rec.ID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("save tamper evidence: %w", err)
	}
	ev := map[string]string{"reason": reason, "expected_gitdir": m.adminDir(rec)}
	if t, err := os.Readlink(filepath.Join(rec.Worktree.Path, ".git")); err == nil {
		ev["symlink_target"] = t
	}
	if content != nil {
		ev["content"] = string(content)
	}
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tamper evidence: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dotgit.json"), b, 0o600); err != nil {
		return fmt.Errorf("save tamper evidence: %w", err)
	}
	rec.EvidencePending = false
	if err := m.writeRecord(rec); err != nil {
		return fmt.Errorf("record worktree taint: %w", err)
	}
	m.log.Warn("worktree tainted", "id", rec.ID, "reason", reason)
	return nil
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
