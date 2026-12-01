package bootstrap

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

// EnrollmentRecord is the owner enrollment contract between seed and the
// daemon's enrollment endpoint. Seed writes it as JSON to
// [EnrollmentPendingFile] (mode 0600, owner munibot). It never contains the
// code itself.
//
// The daemon accepts a code only from a Tailscale-authenticated human, only
// before ExpiresAt, and only once: it compares [HashEnrollmentCode] of the
// submitted code with CodeSHA256 in constant time, binds the owner in one
// transaction, and then atomically renames the file to
// [EnrollmentConsumedFile] (adding ConsumedAt) so the code cannot be reused
// and seed can observe that enrollment finished.
type EnrollmentRecord struct {
	Version    int        `json:"version"`
	CodeSHA256 string     `json:"code_sha256"`
	IssuedAt   time.Time  `json:"issued_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RunID      string     `json:"run_id"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
}

// NormalizeEnrollmentCode removes separators and whitespace and upper-cases
// a code as typed by the owner.
func NormalizeEnrollmentCode(code string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '-' || r == ' ' || r == '\t' || r == '\r' || r == '\n':
			return -1
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		}
		return r
	}, code)
}

// HashEnrollmentCode returns the hex SHA-256 of the normalized code.
func HashEnrollmentCode(code string) string {
	sum := sha256.Sum256([]byte(NormalizeEnrollmentCode(code)))
	return hex.EncodeToString(sum[:])
}

// newEnrollmentCode returns 160 random bits as base32 in groups of four,
// such as "ABCD-EFGH-…".
func newEnrollmentCode() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate enrollment code: %w", err)
	}
	raw := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	var groups []string
	for i := 0; i < len(raw); i += 4 {
		groups = append(groups, raw[i:min(i+4, len(raw))])
	}
	return strings.Join(groups, "-"), nil
}

func enrollmentURL(dns string) string { return "https://" + dns + "/enroll" }

func enrollmentStage(cfg *Config) *stage {
	check := Command{Name: "owner_enrollment.check", Script: script(
		`if [ -f `+EnrollmentConsumedFile+` ]; then echo consumed; cat `+EnrollmentConsumedFile+`;`,
		`elif [ -f `+EnrollmentPendingFile+` ]; then echo pending; cat `+EnrollmentPendingFile+`;`,
		`else echo none; fi`,
	)}
	return &stage{
		cfg: cfg, name: StageOwnerEnrollment, phase: seed.StateEnrollingOwner, tailnet: true,
		plan: func(in seed.Inputs, s settings, _ []error) seed.StagePlan {
			var methodErr error
			if in.Owner.Method != OwnerMethodEnrollmentCode {
				methodErr = fmt.Errorf("owner.method must be %q, got %q", OwnerMethodEnrollmentCode, in.Owner.Method)
			}
			return seed.StagePlan{
				Summary: fmt.Sprintf("Issue a single-use owner enrollment code valid for %s; only its SHA-256 hash is written to the host", s.enrollmentTTL),
				Checks:  []seed.Check{checkResult("owner enrollment method", methodErr, true)},
				Outputs: []string{OutputEnrollmentURL, OutputEnrollExpiresAt},
				Assumptions: []string{
					"The owner redeems the code in the private console from a device signed in to the tailnet as a human user; the daemon binds that Tailscale identity, never the munibot node identity.",
				},
				Warnings: []string{
					"The enrollment code is shown once on this terminal and is never journaled. If it is lost, let it expire and resume to issue a new one.",
					"The console stays uninitialized and denies application access until the code is redeemed.",
				},
			}
		},
		check: func(ctx context.Context, h *host) (bool, error) {
			_, out, err := h.probe(ctx, check)
			if err != nil {
				return false, err
			}
			state, rec, err := parseEnrollment(out)
			if err != nil {
				return false, seed.Transient(err)
			}
			switch state {
			case "consumed":
			case "pending":
				if !h.cfg.Now().Before(rec.ExpiresAt) {
					return false, nil
				}
			default:
				return false, nil
			}
			dns, err := h.output(OutputDaemonDNSName)
			if err != nil {
				return false, err
			}
			if err := h.sc.RecordOutput(ctx, OutputEnrollmentURL, enrollmentURL(dns)); err != nil {
				return false, err
			}
			return true, h.sc.RecordOutput(ctx, OutputEnrollExpiresAt, rec.ExpiresAt.UTC().Format(time.RFC3339))
		},
		apply: func(ctx context.Context, h *host) error {
			dns, err := h.output(OutputDaemonDNSName)
			if err != nil {
				return err
			}
			code, err := newEnrollmentCode()
			if err != nil {
				return err
			}
			now := h.cfg.Now().UTC().Truncate(time.Second)
			rec := EnrollmentRecord{
				Version: 1, CodeSHA256: HashEnrollmentCode(code),
				IssuedAt: now, ExpiresAt: now.Add(h.s.enrollmentTTL), RunID: h.sc.RunID,
			}
			body, err := json.Marshal(rec)
			if err != nil {
				return fmt.Errorf("encode enrollment record: %w", err)
			}
			// Deliver before writing the hash so a crash never leaves a
			// valid code on the host that the operator has not seen.
			if err := h.cfg.DeliverEnrollment(ctx, Enrollment{Code: seed.NewSecret(code), URL: enrollmentURL(dns), ExpiresAt: rec.ExpiresAt}); err != nil {
				return seed.NeedsOperator(fmt.Errorf("deliver enrollment code: %w", err))
			}
			h.log.Info("owner enrollment code issued", "url", enrollmentURL(dns), "expires_at", rec.ExpiresAt)
			_, err = h.exec(ctx, Command{
				Name: "owner_enrollment.apply",
				Script: script(
					`umask 077`,
					`install -d -o munibot -g munibot -m 0700 `+EnrollmentDir,
					`cat > `+EnrollmentPendingFile+`.seed`,
					`chown munibot:munibot `+EnrollmentPendingFile+`.seed`,
					`mv -f `+EnrollmentPendingFile+`.seed `+EnrollmentPendingFile,
				),
				Stdin: append(body, '\n'),
			})
			return err
		},
	}
}

// parseEnrollment parses the enrollment check output: a state line
// ("none", "pending", or "consumed") followed by the record JSON.
func parseEnrollment(out string) (string, EnrollmentRecord, error) {
	var rec EnrollmentRecord
	sc := bufio.NewScanner(strings.NewReader(out))
	if !sc.Scan() {
		return "", rec, fmt.Errorf("empty enrollment status")
	}
	state := strings.TrimSpace(sc.Text())
	rest := strings.TrimSpace(out[len(sc.Text()):])
	switch state {
	case "none":
		return state, rec, nil
	case "pending", "consumed":
		if err := json.Unmarshal([]byte(rest), &rec); err != nil {
			return "", rec, fmt.Errorf("parse enrollment record: %w", err)
		}
		return state, rec, nil
	}
	return "", rec, fmt.Errorf("unexpected enrollment status %q", state)
}
