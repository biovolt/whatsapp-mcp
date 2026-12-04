package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

var nonceRe = regexp.MustCompile(`^[A-Za-z0-9]{16,64}$`)

// Sign returns the lowercase hex HMAC-SHA256 of ts, nonce, method, path and body
// joined by newlines.
func Sign(secret, ts, nonce, method, path string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "\n" + nonce + "\n" + method + "\n" + path + "\n"))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Verifier checks signed requests and rejects replayed nonces.
type Verifier struct {
	secret string
	window time.Duration
	mu     sync.Mutex
	nonces map[string]time.Time
}

func NewVerifier(secret string, window time.Duration) *Verifier {
	return &Verifier{secret: secret, window: window, nonces: map[string]time.Time{}}
}

// Check validates the X-Timestamp, X-Nonce and X-Signature headers. The error is
// for logging only; callers must not expose it to the client.
func (v *Verifier) Check(h http.Header, method, path string, body []byte, now time.Time) error {
	tsStr, nonce, sig := h.Get("X-Timestamp"), h.Get("X-Nonce"), h.Get("X-Signature")
	if tsStr == "" || nonce == "" || sig == "" {
		return errors.New("missing auth header")
	}
	if !nonceRe.MatchString(nonce) {
		return errors.New("bad nonce format")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return errors.New("bad timestamp")
	}
	skew := now.Sub(time.Unix(ts, 0))
	if skew < -v.window || skew > v.window {
		return errors.New("timestamp outside window")
	}
	want := Sign(v.secret, tsStr, nonce, method, path, body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return errors.New("signature mismatch")
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	for n, seen := range v.nonces {
		if now.Sub(seen) > 2*v.window {
			delete(v.nonces, n)
		}
	}
	if _, dup := v.nonces[nonce]; dup {
		return errors.New("nonce replayed")
	}
	v.nonces[nonce] = now
	return nil
}

func (v *Verifier) nonceCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.nonces)
}
