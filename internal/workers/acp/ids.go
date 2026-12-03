package acp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	sealedIDPrefix = "acp-"
	randomIDPrefix = "acpr-"
	sessionIDAAD   = "munibot-acp-session"
)

// sessionIDs maps native ACP session IDs, which are untrusted provider output,
// to opaque exposed IDs. With a key, IDs are sealed deterministically (SIV
// style) so a resumed session keeps its exposed ID and the native handle can
// be recovered from a persisted reference. Without a key, IDs are random and
// cannot be resumed.
type sessionIDs struct {
	aead cipher.AEAD
	mac  []byte
}

func newSessionIDs(key []byte) sessionIDs {
	if len(key) < minSessionIDKeyBytes {
		return sessionIDs{}
	}
	block, _ := aes.NewCipher(key[:32])
	aead, _ := cipher.NewGCM(block)
	return sessionIDs{aead: aead, mac: key}
}

func (k sessionIDs) resumable() bool { return k.aead != nil }

func (k sessionIDs) seal(native acpsdk.SessionId) workers.SessionID {
	if k.aead == nil {
		var b [16]byte
		_, _ = rand.Read(b[:])
		return workers.SessionID(randomIDPrefix + hex.EncodeToString(b[:]))
	}
	mac := hmac.New(sha256.New, k.mac)
	mac.Write([]byte(native))
	nonce := mac.Sum(nil)[:k.aead.NonceSize()]
	out := k.aead.Seal(append([]byte(nil), nonce...), nonce, []byte(native), []byte(sessionIDAAD))
	return workers.SessionID(sealedIDPrefix + base64.RawURLEncoding.EncodeToString(out))
}

func (k sessionIDs) open(id workers.SessionID) (acpsdk.SessionId, bool) {
	if k.aead == nil || !strings.HasPrefix(string(id), sealedIDPrefix) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(string(id), sealedIDPrefix))
	n := k.aead.NonceSize()
	if err != nil || len(raw) <= n {
		return "", false
	}
	plain, err := k.aead.Open(nil, raw[:n], raw[n:], []byte(sessionIDAAD))
	if err != nil || len(plain) == 0 || identifier(string(plain)) != string(plain) {
		return "", false
	}
	return acpsdk.SessionId(plain), true
}
