package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/muniperez/munibot/internal/domain"
)

// shadowTarget is where a writable sandbox's own Git metadata is mounted.
const shadowTarget = "/munibot/git"

var (
	shadowName  = regexp.MustCompile(`^munibot-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	objectID    = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	looseObject = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{38,62}$`)
	packFile    = regexp.MustCompile(`^pack/pack-[0-9a-f]{40,64}\.(?:pack|idx)$`)
)

// shadowManifest is written by the daemon outside the container's reach and
// describes how to import a sandbox's task-branch commits into the mirror.
type shadowManifest struct {
	Mirror   string `json:"mirror"`
	GitDir   string `json:"gitdir"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
	Base     string `json:"base"`
	Format   string `json:"object_format"`
}

func (m *Manager) shadowDir(name string) string {
	return filepath.Join(m.res.worktreeRoot, "sandboxes", name)
}

// shadowGit creates per-sandbox Git metadata for a writable linked worktree
// and returns the host directory to mount read-write at shadowTarget. It is
// a standalone repository whose HEAD is the worktree's task branch and whose
// objects borrow the read-only mirror's through alternates. Commits inside
// the sandbox therefore write only this directory; the mirror and other
// tasks' refs stay read-only. StopSandbox imports the task branch back.
func (m *Manager) shadowGit(name string, lg linkedGit) (string, error) {
	head, err := readSmall(filepath.Join(lg.gitdir, "HEAD"))
	if err != nil {
		return "", err
	}
	branch, ok := strings.CutPrefix(head, "ref: refs/heads/")
	if !ok || !validBranch(branch) {
		return "", fmt.Errorf("writable linked worktrees must have a task branch checked out: %w", domain.ErrFailedPrecondition)
	}
	ctx := context.Background()
	base, err := runGit(ctx, "--git-dir", lg.common, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil || !objectID.MatchString(base) {
		return "", fmt.Errorf("resolve task branch: %w", domain.ErrFailedPrecondition)
	}
	format, err := runGit(ctx, "--git-dir", lg.common, "rev-parse", "--show-object-format")
	if err != nil || (format != "sha1" && format != "sha256") {
		return "", fmt.Errorf("mirror object format: %w", domain.ErrFailedPrecondition)
	}

	dir := m.shadowDir(name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", fmt.Errorf("create sandbox git root: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("create sandbox git dir: %w", err)
	}
	ok = false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	g := filepath.Join(dir, "git")
	cfg := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tlogallrefupdates = false\n"
	if format == "sha256" {
		cfg = "[core]\n\trepositoryformatversion = 1\n\tbare = false\n\tlogallrefupdates = false\n[extensions]\n\tobjectformat = sha256\n"
	}
	files := map[string]string{
		"HEAD":                    "ref: refs/heads/" + branch + "\n",
		"config":                  cfg,
		"objects/info/alternates": filepath.ToSlash(filepath.Join(lg.commonLit, "objects")) + "\n",
		"refs/heads/" + branch:    base + "\n",
	}
	for _, d := range []string{"objects/pack", "refs/tags"} {
		if err := os.MkdirAll(filepath.Join(g, d), 0o700); err != nil {
			return "", err
		}
	}
	for rel, content := range files {
		p := filepath.Join(g, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	if index, err := os.ReadFile(filepath.Join(lg.gitdir, "index")); err == nil {
		if err := os.WriteFile(filepath.Join(g, "index"), index, 0o600); err != nil {
			return "", err
		}
	}
	man, err := json.Marshal(shadowManifest{
		Mirror: lg.common, GitDir: lg.gitdir, Worktree: lg.worktree, Branch: branch, Base: base, Format: format,
	})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), man, 0o600); err != nil {
		return "", err
	}
	if os.Geteuid() == 0 {
		if err := chownTree(g, m.res.ids); err != nil {
			return "", err
		}
	}
	ok = true
	return g, nil
}

// importGit fast-forwards the mirror's task branch to the sandbox's commit.
// The container must be stopped. Its Git directory is untrusted: only
// regular object files are copied into a daemon-created repository, Git
// never reads the sandbox's config, and fetched objects are fsck-checked.
// Importing is idempotent and refuses anything but a fast-forward of the
// branch from the commit it had at sandbox creation.
func (m *Manager) importGit(ctx context.Context, name string) error {
	if !shadowName.MatchString(name) {
		return fmt.Errorf("malformed sandbox git label: %w", domain.ErrInvalid)
	}
	dir := m.shadowDir(name)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read sandbox git manifest: %w", err)
	}
	var man shadowManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return fmt.Errorf("parse sandbox git manifest: %w: %w", domain.ErrInvalid, err)
	}
	g := filepath.Join(dir, "git")
	sha, err := readShadowRef(ctx, g, man.Branch)
	if err != nil {
		return err
	}
	if sha == man.Base {
		return nil
	}
	cur, err := runGit(ctx, "--git-dir", man.Mirror, "rev-parse", "--verify", "--quiet", "refs/heads/"+man.Branch)
	if err != nil {
		return fmt.Errorf("resolve mirror task branch: %w", err)
	}
	if cur == sha {
		return nil
	}
	if cur != man.Base {
		return fmt.Errorf("mirror task branch moved since the sandbox started: %w", domain.ErrConflict)
	}

	imp := filepath.Join(dir, "import")
	if err := os.RemoveAll(imp); err != nil {
		return err
	}
	defer os.RemoveAll(imp)
	if _, err := runGit(ctx, "init", "-q", "--bare", "--object-format="+man.Format, imp); err != nil {
		return err
	}
	if err := copyObjects(ctx, filepath.Join(g, "objects"), filepath.Join(imp, "objects")); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(imp, "objects", "info", "alternates"), []byte(filepath.Join(man.Mirror, "objects")+"\n"), 0o600); err != nil {
		return err
	}
	if _, err := runGit(ctx, "--git-dir", imp, "update-ref", "refs/heads/import", sha); err != nil {
		return fmt.Errorf("sandbox commit is not available: %w: %w", domain.ErrInvalid, err)
	}
	tmp := "refs/munibot/import/" + name
	if _, err := runGit(ctx, "-c", "protocol.file.allow=always", "-c", "fetch.fsckObjects=true", "--git-dir", man.Mirror,
		"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--", imp, "+refs/heads/import:"+tmp); err != nil {
		return fmt.Errorf("import sandbox commits: %w: %w", domain.ErrInvalid, err)
	}
	defer func() { _, _ = runGit(context.WithoutCancel(ctx), "--git-dir", man.Mirror, "update-ref", "-d", tmp) }()
	if _, err := runGit(ctx, "--git-dir", man.Mirror, "merge-base", "--is-ancestor", man.Base, sha); err != nil {
		return fmt.Errorf("sandbox task branch is not a fast-forward: %w", domain.ErrPermissionDenied)
	}
	if _, err := runGit(ctx, "--git-dir", man.Mirror, "update-ref", "refs/heads/"+man.Branch, sha, man.Base); err != nil {
		return fmt.Errorf("advance mirror task branch: %w", domain.ErrConflict)
	}
	// Keep the host checkout's index in step with its new HEAD, so the
	// committed files do not appear as staged changes on the host.
	if _, err := runGit(ctx, "--git-dir", man.GitDir, "--work-tree", man.Worktree, "read-tree", sha); err != nil {
		return fmt.Errorf("refresh worktree index: %w", err)
	}
	m.opts.Logger.Info("imported sandbox commits", "branch", man.Branch, "head", sha)
	return nil
}

// readShadowRef reads refs/heads/<branch> (loose, else packed) from the
// untrusted sandbox Git dir without following symlinks.
func readShadowRef(ctx context.Context, g, branch string) (string, error) {
	rel := "refs/heads/" + branch
	if b, err := readNoSymlinks(ctx, g, rel); err == nil {
		if sha := strings.TrimSpace(string(b)); objectID.MatchString(sha) {
			return sha, nil
		}
		return "", fmt.Errorf("malformed sandbox task ref: %w", domain.ErrInvalid)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	b, err := readNoSymlinks(ctx, g, "packed-refs")
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("sandbox task ref is missing: %w", domain.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if sha, ref, ok := strings.Cut(sc.Text(), " "); ok && ref == rel && objectID.MatchString(sha) {
			return sha, nil
		}
	}
	return "", fmt.Errorf("sandbox task ref is missing: %w", domain.ErrNotFound)
}

// maxImportBytes bounds what an import copies out of sandbox Git metadata.
const maxImportBytes = 4 << 30

// readNoSymlinks reads root/rel, refusing a symlink at any component and
// anything but a regular file.
func readNoSymlinks(ctx context.Context, root, rel string) ([]byte, error) {
	p := root
	for _, part := range strings.Split(rel, "/") {
		p = filepath.Join(p, part)
		info, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("sandbox git path is a symlink: %w", domain.ErrPermissionDenied)
		}
	}
	f, err := openRegular(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(ctxReader{ctx, io.LimitReader(f, 1<<20)})
}

// openRegular opens p for reading without following a final symlink or
// blocking on a FIFO or device the sandbox may have swapped in, then
// requires the opened file to be regular.
func openRegular(p string) (*os.File, error) {
	if info, err := os.Lstat(p); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("sandbox git path is not a regular file: %w", domain.ErrPermissionDenied)
	}
	f, err := os.OpenFile(p, os.O_RDONLY|oNoFollow|oNonBlock, 0)
	if err != nil {
		return nil, fmt.Errorf("open sandbox git path: %w: %w", domain.ErrPermissionDenied, err)
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("sandbox git path is not a regular file: %w", domain.ErrPermissionDenied)
	}
	return f, nil
}

// ctxReader stops a copy once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// copyObjects copies loose objects and packs, regular files only, from the
// untrusted src into dst. Everything else (alternates, symlinks, FIFOs) is
// skipped or refused, and the copy stops with ctx or at maxImportBytes.
func copyObjects(ctx context.Context, src, dst string) error {
	if info, err := os.Lstat(src); err != nil || !info.IsDir() {
		return fmt.Errorf("sandbox objects dir: %w", domain.ErrInvalid)
	}
	budget := int64(maxImportBytes)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() || !d.Type().IsRegular() || (!looseObject.MatchString(rel) && !packFile.MatchString(rel)) {
			return nil
		}
		in, err := openRegular(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, ctxReader{ctx, io.LimitReader(in, budget+1)})
		budget -= n
		if err == nil && budget < 0 {
			err = fmt.Errorf("sandbox git objects exceed the import limit: %w", domain.ErrInvalid)
		}
		if err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
}

// removeShadow deletes a sandbox's Git metadata.
func (m *Manager) removeShadow(name string) error {
	if !shadowName.MatchString(name) {
		return nil
	}
	return os.RemoveAll(m.shadowDir(name))
}

func chownTree(root string, ids uidGID) error {
	return filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, ids.uid, ids.gid)
	})
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

func validBranch(b string) bool {
	return branchName.MatchString(b) && !strings.Contains(b, "..") && !strings.Contains(b, "//") &&
		!strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock") && !strings.Contains(b, "/.")
}

// runGit runs trusted Git on daemon-owned repositories with no user or
// system configuration and returns trimmed stdout.
func runGit(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		// Auto gc/maintenance detaches a background process that can keep writing into the repository after git returns.
		"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=gc.auto", "GIT_CONFIG_VALUE_0=0",
		"GIT_CONFIG_KEY_1=gc.autoDetach", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=maintenance.auto", "GIT_CONFIG_VALUE_2=false",
		"PATH=" + os.Getenv("PATH")}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[len(args)-1], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
