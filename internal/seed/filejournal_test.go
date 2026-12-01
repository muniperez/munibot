package seed

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFileJournalDurabilityAndPermissions(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "journal")
	j, err := OpenFileJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := fixturePlan()
	d := mustDigest(t, p)
	if _, err := j.Append(ctx, Event{RunID: p.RunID, Type: EventPlanned, Plan: p, Digest: d}); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Append(ctx, Event{RunID: p.RunID, Type: EventApproved, Digest: d}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, p.RunID+".jsonl")
	if runtime.GOOS != "windows" {
		for path, want := range map[string]os.FileMode{dir: 0o700, file: 0o600} {
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s mode = %s, want %s", path, fi.Mode().Perm(), want)
			}
		}
	}

	// Simulate a crash mid-write: a torn, unterminated final line.
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"seq":3,"type":"state_cha`)
	_ = f.Close()

	j2, err := OpenFileJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := j2.Events(ctx, p.RunID)
	if err != nil || len(evs) != 2 {
		t.Fatalf("events after torn write = %d, %v", len(evs), err)
	}
	ev, err := j2.Append(ctx, Event{RunID: p.RunID, Type: EventStateChanged, State: StateProvisioning})
	if err != nil || ev.Seq != 3 {
		t.Fatalf("append after torn write: seq=%d err=%v", ev.Seq, err)
	}
	evs, _ = j2.Events(ctx, p.RunID)
	run, err := Replay(evs)
	if err != nil {
		t.Fatal(err)
	}
	if run.State != StateProvisioning || run.Approval == nil || run.Digest != d {
		t.Fatalf("replayed run = %+v", run)
	}
	if ids, _ := j2.Runs(ctx); len(ids) != 1 || ids[0] != p.RunID {
		t.Fatalf("runs = %v", ids)
	}
	if _, err := j2.Events(ctx, "seed-missing"); !errors.Is(err, ErrRunNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	if _, err := j2.Append(ctx, Event{RunID: "../escape", Type: EventPlanned}); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("unsafe run id accepted: %v", err)
	}
}

func TestFileJournalRejectsSharedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions only")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileJournal(dir); err == nil {
		t.Fatal("group/other-accessible journal directory accepted")
	}
}

func TestFileJournalLockIsExclusiveAcrossHandles(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "journal")
	a, err := OpenFileJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := OpenFileJournal(dir)
	unlock, err := a.Lock(ctx, "seed-x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(ctx, "seed-x"); !errors.Is(err, ErrRunLocked) {
		t.Fatalf("second lock: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	unlock, err = b.Lock(ctx, "seed-x")
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	_ = unlock()
	if ids, _ := a.Runs(ctx); len(ids) != 0 {
		t.Fatalf("lock file listed as run: %v", ids)
	}
}

func TestFileJournalRejectsOversizedRecord(t *testing.T) {
	ctx := context.Background()
	j, err := OpenFileJournal(filepath.Join(t.TempDir(), "journal"))
	if err != nil {
		t.Fatal(err)
	}
	p := fixturePlan()
	if _, err := j.Append(ctx, Event{RunID: p.RunID, Type: EventPlanned, Plan: p, Digest: mustDigest(t, p)}); err != nil {
		t.Fatal(err)
	}
	big := Event{RunID: p.RunID, Type: EventOutputRecorded, Key: "k", Value: strings.Repeat("x", MaxRecordSize)}
	if _, err := j.Append(ctx, big); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("oversized append: %v", err)
	}
	if evs, err := j.Events(ctx, p.RunID); err != nil || len(evs) != 1 {
		t.Fatalf("journal after rejected append: %d %v", len(evs), err)
	}
}
