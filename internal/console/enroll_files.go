package console

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/seed/bootstrap"
)

const (
	pendingEnrollment  = "owner.json"
	claimedEnrollment  = "owner.redeeming.json"
	consumedEnrollment = "owner.consumed.json"
)

var errNoEnrollment = errors.New("owner enrollment file not found")

type enrollmentRecord struct {
	bootstrap.EnrollmentRecord
	hash [sha256.Size]byte
}

func (rec enrollmentRecord) allows(id domain.ExternalIdentity) bool {
	return rec.TailscaleUserID != "" && rec.TailscaleUserID == id.Subject
}

func (rec enrollmentRecord) valid(id domain.ExternalIdentity, code string, now time.Time) bool {
	if rec.ConsumedAt != nil || !now.Before(rec.ExpiresAt) || !rec.allows(id) {
		return false
	}
	code = bootstrap.NormalizeEnrollmentCode(code)
	sum := sha256.Sum256([]byte(code))
	return subtle.ConstantTimeCompare(sum[:], rec.hash[:]) == 1 && code != ""
}

type enrollmentFiles struct{ dir string }

func (f enrollmentFiles) path(name string) string { return filepath.Join(f.dir, name) }

func (f enrollmentFiles) exists(name string) (bool, error) {
	_, err := os.Lstat(f.path(name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("check enrollment file: %w", err)
	}
	return err == nil, nil
}

func (f enrollmentFiles) pending() (enrollmentRecord, error) { return f.read(pendingEnrollment) }

func (f enrollmentFiles) read(name string) (enrollmentRecord, error) {
	var rec enrollmentRecord
	file, err := os.Open(f.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return rec, errNoEnrollment
	}
	if err != nil {
		return rec, fmt.Errorf("open enrollment record: %w", err)
	}
	defer file.Close()
	const maxRecordBytes = 16 << 10
	body, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return rec, fmt.Errorf("read enrollment record: %w", err)
	}
	if len(body) > maxRecordBytes {
		return rec, errors.New("enrollment record is too large")
	}
	if err := json.Unmarshal(body, &rec.EnrollmentRecord); err != nil {
		// JSON unmarshaling errors can include the field value.
		return rec, errors.New("malformed enrollment record")
	}
	if rec.Version != 1 || rec.TailscaleUserID == "" || rec.ExpiresAt.IsZero() || len(rec.CodeSHA256) != sha256.Size*2 {
		return rec, errors.New("invalid enrollment record")
	}
	if _, err := hex.Decode(rec.hash[:], []byte(rec.CodeSHA256)); err != nil {
		return rec, errors.New("invalid enrollment record")
	}
	return rec, nil
}

func (f enrollmentFiles) claim() (enrollmentRecord, error) {
	if err := os.Rename(f.path(pendingEnrollment), f.path(claimedEnrollment)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return enrollmentRecord{}, errNoEnrollment
		}
		return enrollmentRecord{}, fmt.Errorf("claim enrollment record: %w", err)
	}
	if err := f.syncDir(); err != nil {
		return enrollmentRecord{}, err
	}
	return f.read(claimedEnrollment)
}

func (f enrollmentFiles) restore() error {
	// Link instead of renaming back: never overwrite a code reissued by
	// seed while an enrollment was in progress.
	claim := f.path(claimedEnrollment)
	err := os.Link(claim, f.path(pendingEnrollment))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("restore pending enrollment: %w", err)
	}
	if err := os.Remove(claim); err != nil {
		return fmt.Errorf("remove enrollment claim: %w", err)
	}
	return f.syncDir()
}

func (f enrollmentFiles) consume(rec enrollmentRecord, subject string, now time.Time) error {
	rec.TailscaleUserID = subject
	rec.ConsumedAt = &now
	file, err := os.CreateTemp(f.dir, ".owner-consumed-*")
	if err != nil {
		return fmt.Errorf("stage consumed enrollment: %w", err)
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(rec.EnrollmentRecord)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write consumed enrollment: %w", err)
	}
	if err := os.Rename(file.Name(), f.path(claimedEnrollment)); err != nil {
		return fmt.Errorf("update claimed enrollment: %w", err)
	}
	if err := os.Rename(f.path(claimedEnrollment), f.path(consumedEnrollment)); err != nil {
		return fmt.Errorf("publish consumed enrollment: %w", err)
	}
	return f.syncDir()
}

func (f enrollmentFiles) syncDir() error {
	dir, err := os.Open(f.dir)
	if err != nil {
		return fmt.Errorf("open enrollment directory: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync enrollment directory: %w", err)
	}
	return nil
}
