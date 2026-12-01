package link

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
)

// Discord codes are 12 Crockford base32 symbols (60 random bits), shown as
// XXXX-XXXX-XXXX. Expiry, single use, and attempt limits bound guessing.
const (
	codeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	codeLen      = 12

	issueLockKind = "discord_link_issue"
	issueLockTTL  = 30 * time.Second
)

// DiscordCode is a freshly issued link code. Code is shown once and never
// stored or logged.
type DiscordCode struct {
	Code      string
	ExpiresAt time.Time
}

// IssueDiscordCode issues a single-use Discord link code for actor,
// superseding any earlier unused code.
func (s *Service) IssueDiscordCode(ctx context.Context, actor domain.Actor) (DiscordCode, error) {
	if err := actor.Validate(); err != nil {
		return DiscordCode{}, err
	}
	if !s.issueLimits.allow(actor.UserID.String()) {
		return DiscordCode{}, ErrRateLimited
	}
	code, err := s.newCode()
	if err != nil {
		return DiscordCode{}, err
	}
	now := s.cfg.Clock.Now()
	c := domain.OneTimeCode{
		ID:          ports.NewID[domain.OneTimeCodeID](s.cfg.IDs),
		Purpose:     domain.CodeDiscordLink,
		Hash:        domain.HashCode(code),
		WorkspaceID: actor.WorkspaceID,
		OwnerID:     actor.UserID,
		CreatedAt:   now,
		ExpiresAt:   now.Add(s.cfg.CodeTTL),
	}
	err = s.cfg.Store.InTx(ctx, func(ctx context.Context) error {
		// The lease row is the per-user issuance lock: concurrent issuers
		// block on it, so revoke+insert never leaves two usable codes.
		key := domain.LeaseKey{WorkspaceID: actor.WorkspaceID, Kind: issueLockKind, ID: actor.UserID.String()}
		lease, err := s.cfg.Store.Leases().AcquireLease(ctx, key, actor.UserID, "auth.link", issueLockTTL)
		if errors.Is(err, domain.ErrConflict) {
			return domain.Transient(domain.KindUnavailable, "link_code_busy", "another link code is being issued; try again", err)
		}
		if err != nil {
			return fmt.Errorf("lock link code issuance: %w", err)
		}
		if _, err := s.cfg.Store.Codes().RevokeCodes(ctx, domain.CodeDiscordLink, actor.UserID); err != nil {
			return fmt.Errorf("revoke link codes: %w", err)
		}
		if err := s.cfg.Store.Codes().CreateCode(ctx, c); err != nil {
			return fmt.Errorf("create link code: %w", err)
		}
		if err := s.cfg.Store.Leases().ReleaseLease(ctx, key, lease.Token); err != nil {
			return fmt.Errorf("unlock link code issuance: %w", err)
		}
		return nil
	})
	if err != nil {
		return DiscordCode{}, err
	}
	return DiscordCode{Code: code[:4] + "-" + code[4:8] + "-" + code[8:], ExpiresAt: c.ExpiresAt}, nil
}

func (s *Service) newCode() (string, error) {
	r := s.cfg.Rand
	if r == nil {
		r = rand.Reader
	}
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", fmt.Errorf("generate link code: %w", err)
	}
	n := binary.BigEndian.Uint64(b[:]) >> 4
	out := make([]byte, codeLen)
	for i := codeLen - 1; i >= 0; i-- {
		out[i] = codeAlphabet[n&31]
		n >>= 5
	}
	return string(out), nil
}

// normalizeCode accepts the displayed form with any case, separators, and
// the usual Crockford confusables. It reports false for malformed input.
func normalizeCode(in string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(in) {
		switch r {
		case '-', ' ':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		if !strings.ContainsRune(codeAlphabet, r) {
			return "", false
		}
		b.WriteRune(r)
		if b.Len() > codeLen {
			return "", false
		}
	}
	return b.String(), b.Len() == codeLen
}

// RedeemLinkCode binds the verified Discord identity id to the user who
// issued code. It implements the Discord gateway's LinkRedeemer. id must come
// from the gateway's authenticated event, never from message text.
func (s *Service) RedeemLinkCode(ctx context.Context, id domain.ExternalIdentity, code string) error {
	if err := id.Validate(); err != nil {
		return err
	}
	if id.Provider != domain.ProviderDiscord {
		return ErrNotLinkable
	}
	src := domain.SourceRef{Source: domain.SourceDiscord, Key: "link"}
	if !s.redeemLimits.allow(id.Subject) || !s.redeemGlobal.AllowN(s.cfg.Clock.Now(), 1) {
		s.auditDenial(ctx, domain.Actor{}, ErrRateLimited, src)
		return ErrRateLimited
	}
	norm, ok := normalizeCode(code)
	if !ok {
		s.auditDenial(ctx, domain.Actor{}, ErrInvalidCode, src)
		return ErrInvalidCode
	}
	want := domain.HashCode(norm)
	// Bound attempts against any one code value, across identities.
	if !s.codeLimits.allow(hex.EncodeToString(want[:])) {
		s.auditDenial(ctx, domain.Actor{}, ErrRateLimited, src)
		return ErrRateLimited
	}
	var actor domain.Actor
	err := s.cfg.Store.InTx(ctx, func(ctx context.Context) error {
		c, err := s.cfg.Store.Codes().ConsumeCode(ctx, domain.CodeDiscordLink, want)
		if errors.Is(err, domain.ErrNotFound) {
			return ErrInvalidCode
		}
		if err != nil {
			return fmt.Errorf("consume link code: %w", err)
		}
		if subtle.ConstantTimeCompare(c.Hash[:], want[:]) != 1 || !c.ExpiresAt.After(s.cfg.Clock.Now()) {
			return ErrInvalidCode
		}
		actor = domain.Actor{UserID: c.OwnerID, WorkspaceID: c.WorkspaceID}
		src.Key = "link:" + c.ID.String()
		_, err = s.bind(ctx, actor, id, src, "discord_code")
		return err
	})
	if err != nil {
		if !domain.IsRetryable(err) && domain.KindOf(err) != domain.KindInternal {
			s.auditDenial(ctx, actor, err, src)
		}
		return err
	}
	s.log.InfoContext(ctx, "discord identity linked", "user", actor.UserID)
	return nil
}
