package seed

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/gofrs/flock"
)

const (
	journalExt = ".jsonl"
	lockExt    = ".lock"
)

// MaxRecordSize is the largest encoded journal event, including its
// trailing newline, that FileJournal writes or reads.
const MaxRecordSize = 16 * 1024 * 1024

// FileJournal stores each run as an append-only JSON Lines file
// <dir>/<run-id>.jsonl. The directory is created with mode 0700 and files
// with mode 0600; every append is fsynced before it is acknowledged. A
// trailing partial line left by a crash mid-write is ignored on read and
// truncated before the next append.
//
// Appends are serialized within a process by a mutex. Seed invocations in
// different processes coordinate through [FileJournal.Lock], an flock-based
// lock file <dir>/<run-id>.lock that the engine holds for the whole of every
// apply, resume, and cancel.
type FileJournal struct {
	dir string
	mu  sync.Mutex
}

// OpenFileJournal opens or creates a journal directory and verifies that it
// is private to the current user.
func OpenFileJournal(dir string) (*FileJournal, error) {
	if dir == "" {
		return nil, errors.New("seed: journal directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create journal directory: %w", err)
	}
	j := &FileJournal{dir: dir}
	if err := j.CheckPermissions(); err != nil {
		return nil, err
	}
	return j, nil
}

// Dir returns the journal directory.
func (j *FileJournal) Dir() string { return j.dir }

// CheckPermissions verifies that the journal directory is not accessible to
// group or other users. It is a no-op on Windows.
func (j *FileJournal) CheckPermissions() error {
	fi, err := os.Stat(j.dir)
	if err != nil {
		return fmt.Errorf("stat journal directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("seed: journal path %s is not a directory", j.dir)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("seed: journal directory %s has mode %s; want 0700", j.dir, fi.Mode().Perm())
	}
	return nil
}

func (j *FileJournal) path(runID string) string {
	return filepath.Join(j.dir, runID+journalExt)
}

// Append implements [Journal].
func (j *FileJournal) Append(_ context.Context, ev Event) (Event, error) {
	if err := ValidateRunID(ev.RunID); err != nil {
		return Event{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	p := j.path(ev.RunID)
	existing, validLen, err := readEvents(p)
	isNew := errors.Is(err, fs.ErrNotExist)
	if err != nil && !isNew {
		return Event{}, err
	}
	ev.Seq = int64(len(existing) + 1)
	line, err := json.Marshal(ev)
	if err != nil {
		return Event{}, fmt.Errorf("encode journal event: %w", err)
	}
	line = append(line, '\n')
	if len(line) > MaxRecordSize {
		return Event{}, fmt.Errorf("%w: %d bytes exceeds %d", ErrRecordTooLarge, len(line), MaxRecordSize)
	}

	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return Event{}, fmt.Errorf("open journal: %w", err)
	}
	defer f.Close()
	// Drop any torn trailing write before appending.
	if err := f.Truncate(validLen); err != nil {
		return Event{}, fmt.Errorf("truncate journal: %w", err)
	}
	if _, err := f.WriteAt(line, validLen); err != nil {
		return Event{}, fmt.Errorf("write journal: %w", err)
	}
	if err := f.Sync(); err != nil {
		return Event{}, fmt.Errorf("sync journal: %w", err)
	}
	if isNew {
		if err := syncDir(j.dir); err != nil {
			return Event{}, err
		}
	}
	return ev, nil
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open journal directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync journal directory: %w", err)
	}
	return nil
}

// Events implements [Journal].
func (j *FileJournal) Events(_ context.Context, runID string) ([]Event, error) {
	if err := ValidateRunID(runID); err != nil {
		return nil, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	evs, _, err := readEvents(j.path(runID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrRunNotFound, runID)
	}
	return evs, err
}

// readEvents returns the complete events in p and the byte length they
// occupy. An unterminated final line is treated as a torn write.
func readEvents(p string) ([]Event, int64, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("read journal: %w", err)
	}
	var (
		evs      []Event
		validLen int64
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), MaxRecordSize)
	for sc.Scan() {
		line := sc.Bytes()
		end := validLen + int64(len(line)) + 1
		if end > int64(len(data)) {
			break // unterminated final line
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, 0, fmt.Errorf("decode journal %s line %d: %w", filepath.Base(p), len(evs)+1, err)
		}
		evs = append(evs, ev)
		validLen = end
	}
	if err := sc.Err(); err != nil {
		return nil, 0, fmt.Errorf("scan journal: %w", err)
	}
	return evs, validLen, nil
}

// Runs implements [Journal].
func (j *FileJournal) Runs(_ context.Context) ([]string, error) {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, fmt.Errorf("list journal: %w", err)
	}
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), journalExt); ok && !e.IsDir() && ValidateRunID(id) == nil {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// Lock implements [Journal] with an exclusive, non-blocking flock on
// <dir>/<run-id>.lock. The OS releases the lock if the process dies.
func (j *FileJournal) Lock(_ context.Context, runID string) (func() error, error) {
	if err := ValidateRunID(runID); err != nil {
		return nil, err
	}
	fl := flock.New(filepath.Join(j.dir, runID+lockExt), flock.SetPermissions(0o600))
	ok, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("lock run %s: %w", runID, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s (lock file %s)", ErrRunLocked, runID, fl.Path())
	}
	return fl.Unlock, nil
}
