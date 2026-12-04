package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"time"
)

type entry struct {
	phone    string
	hash     [sha256.Size]byte
	expires  time.Time
	attempts int
}

// Store keeps pending OTPs in memory. Only sha256(requestID + ":" + code) is stored.
type Store struct {
	mu          sync.Mutex
	ttl         time.Duration
	maxAttempts int
	rnd         io.Reader
	entries     map[string]*entry
	byPhone     map[string]string
}

func NewStore(ttl time.Duration, maxAttempts int, rnd io.Reader) *Store {
	return &Store{
		ttl:         ttl,
		maxAttempts: maxAttempts,
		rnd:         rnd,
		entries:     map[string]*entry{},
		byPhone:     map[string]string{},
	}
}

func codeHash(requestID, code string) [sha256.Size]byte {
	return sha256.Sum256([]byte(requestID + ":" + code))
}

// Create issues a new code for phone, replacing any pending one for that phone.
func (s *Store) Create(phone string, now time.Time) (requestID, code string, err error) {
	n, err := rand.Int(s.rnd, big.NewInt(1000000))
	if err != nil {
		return "", "", err
	}
	code = fmt.Sprintf("%06d", n.Int64())
	idBytes := make([]byte, 16)
	if _, err := io.ReadFull(s.rnd, idBytes); err != nil {
		return "", "", err
	}
	requestID = hex.EncodeToString(idBytes)

	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.entries {
		if !now.Before(e.expires) {
			s.remove(id)
		}
	}
	if old, ok := s.byPhone[phone]; ok {
		s.remove(old)
	}
	s.entries[requestID] = &entry{phone: phone, hash: codeHash(requestID, code), expires: now.Add(s.ttl)}
	s.byPhone[phone] = requestID
	return requestID, code, nil
}

// Verify reports whether code is the live code for requestID. A correct code
// is consumed; the entry is also dropped once it is expired or out of attempts.
func (s *Store) Verify(requestID, code string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[requestID]
	if !ok {
		return false
	}
	if !now.Before(e.expires) || e.attempts >= s.maxAttempts {
		s.remove(requestID)
		return false
	}
	code = strings.Join(strings.Fields(code), "")
	h := codeHash(requestID, code)
	if subtle.ConstantTimeCompare(h[:], e.hash[:]) == 1 {
		s.remove(requestID)
		return true
	}
	e.attempts++
	if e.attempts >= s.maxAttempts {
		s.remove(requestID)
	}
	return false
}

// Discard drops a pending code, e.g. when the WhatsApp send failed.
func (s *Store) Discard(requestID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(requestID)
}

// remove must be called with s.mu held.
func (s *Store) remove(requestID string) {
	e, ok := s.entries[requestID]
	if !ok {
		return
	}
	delete(s.entries, requestID)
	if s.byPhone[e.phone] == requestID {
		delete(s.byPhone, e.phone)
	}
}
