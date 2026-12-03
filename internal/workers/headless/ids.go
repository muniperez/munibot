package headless

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/muniperez/munibot/internal/workers"
)

const (
	idPrefix       = "hl-"
	maxNativeIDLen = 256
)

// validNativeID reports whether a CLI-reported ID is short, printable UTF-8.
func validNativeID(id string) bool {
	if id == "" || len(id) > maxNativeIDLen || !utf8.ValidString(id) {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool { return unicode.IsControl(r) })
}

// sealSessionID exposes a native session ID only as an opaque, authenticated
// token. The nonce is derived from the ID (deterministic, SIV style) so a
// resumed session keeps the same exposed ID. It requires Spec.SessionIDKey.
func (w *Worker) sealSessionID(native string) workers.SessionID {
	key := w.spec.SessionIDKey
	if len(key) < 32 || !validNativeID(native) {
		return newSessionID()
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(native))
	aead := w.aead()
	nonce := mac.Sum(nil)[:aead.NonceSize()]
	out := aead.Seal(append([]byte(nil), nonce...), nonce, []byte(native), []byte("munibot-headless-session"))
	return workers.SessionID(idPrefix + base64.RawURLEncoding.EncodeToString(out))
}

// openSessionID recovers the native ID from an exposed one.
func (w *Worker) openSessionID(id workers.SessionID) (string, bool) {
	if len(w.spec.SessionIDKey) < 32 || !strings.HasPrefix(string(id), idPrefix) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(string(id), idPrefix))
	aead := w.aead()
	if err != nil || len(raw) <= aead.NonceSize() {
		return "", false
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte("munibot-headless-session"))
	if err != nil || !validNativeID(string(plain)) {
		return "", false
	}
	return string(plain), true
}

func (w *Worker) aead() cipher.AEAD {
	block, _ := aes.NewCipher(w.spec.SessionIDKey[:32])
	aead, _ := cipher.NewGCM(block)
	return aead
}
