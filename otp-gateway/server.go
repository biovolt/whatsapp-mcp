package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	maxBodyBytes  = 4096
	maxCodeLength = 32
	authWindow    = 300 * time.Second
)

type server struct {
	cfg      Config
	sender   Sender
	clock    func() time.Time
	verifier *Verifier
	store    *Store
	mux      *http.ServeMux

	limitMu  sync.Mutex // makes check-then-record across the limiters atomic
	phone15m *Limiter
	phone24h *Limiter
	ip1h     *Limiter
	global1h *Limiter
	notOnWA  *Limiter // shared bucket for "not on WhatsApp" answers
}

// NewServer builds the gateway's HTTP handler.
func NewServer(cfg Config, sender Sender, clock func() time.Time) http.Handler {
	s := &server{
		cfg:      cfg,
		sender:   sender,
		clock:    clock,
		verifier: NewVerifier(cfg.SigningSecret, authWindow),
		store:    NewStore(cfg.TTL, cfg.MaxAttempts, rand.Reader),
		phone15m: NewLimiter(cfg.LimitPhone15m, 15*time.Minute),
		phone24h: NewLimiter(cfg.LimitPhone24h, 24*time.Hour),
		ip1h:     NewLimiter(cfg.LimitIP1h, time.Hour),
		global1h: NewLimiter(cfg.LimitGlobal1h, time.Hour),
		notOnWA:  NewLimiter(cfg.LimitNotOnWA1h, time.Hour),
		mux:      http.NewServeMux(),
	}
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	s.mux.HandleFunc("/v1/otp/send", s.post(s.handleSend))
	s.mux.HandleFunc("/v1/otp/verify", s.post(s.handleVerify))
	return s
}

// logWriter records the status and lets handlers attach a phone and reason so
// ServeHTTP can write exactly one log line per request.
type logWriter struct {
	http.ResponseWriter
	status        int
	phone, reason string
}

func (l *logWriter) WriteHeader(status int) {
	l.status = status
	l.ResponseWriter.WriteHeader(status)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	lw := &logWriter{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(lw, r)
	log.Printf("path=%q status=%d phone=%s reason=%q", r.URL.Path, lw.status, maskPhone(lw.phone), lw.reason)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// outcome is what a handler decided; post writes it and logs one line.
type outcome struct {
	status int
	body   any
	phone  string // normalised; masked when logged
	reason string
}

func maskPhone(p string) string {
	if len(p) <= 4 {
		return strings.Repeat("*", len(p))
	}
	return strings.Repeat("*", len(p)-4) + p[len(p)-4:]
}

func fail(status int, code, reason, phone string) outcome {
	return outcome{status: status, body: map[string]string{"error": code}, phone: phone, reason: reason}
}

type handlerFunc func(ctx context.Context, body []byte, now time.Time) outcome

// post enforces POST, the body cap and the signature, then runs h with the body.
func (s *server) post(h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var o outcome
		if r.Method != http.MethodPost {
			o = fail(http.StatusMethodNotAllowed, "method_not_allowed", "wrong method", "")
		} else if body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes)); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				o = fail(http.StatusRequestEntityTooLarge, "request_too_large", "body over cap", "")
			} else {
				o = fail(http.StatusBadRequest, "invalid_request", "body read failed", "")
			}
		} else if err := s.verifier.Check(r.Header, r.Method, r.URL.Path, body, s.clock()); err != nil {
			o = fail(http.StatusUnauthorized, "unauthorized", err.Error(), "")
		} else {
			o = h(r.Context(), body, s.clock())
		}
		writeJSON(w, o.status, o.body)
		if lw, ok := w.(*logWriter); ok {
			lw.phone, lw.reason = o.phone, o.reason
		}
	}
}

// recordMode says what admit records once every limit allows.
type recordMode int

const (
	recordNone   recordMode = iota // check only
	recordGlobal                   // the global limit only (a failed lookup that sends nothing)
	recordAll                      // all four limits (a message is sent)
)

// admit checks all four limits and records per mode only if every one
// allows. A refusal returns the longest wait among the refusing limiters,
// rounded up to whole seconds (minimum 1), and records nothing.
func (s *server) admit(phone, ip string, now time.Time, mode recordMode) (ok bool, retryAfter int) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	checks := []struct {
		l   *Limiter
		key string
	}{{s.phone15m, phone}, {s.phone24h, phone}, {s.ip1h, ip}, {s.global1h, "all"}}
	refused := false
	for _, c := range checks {
		if allowed, wait := c.l.Check(c.key, now); !allowed {
			secs := int((wait + time.Second - 1) / time.Second)
			if secs < 1 {
				secs = 1
			}
			refused = true
			if secs > retryAfter {
				retryAfter = secs
			}
		}
	}
	if refused {
		return false, retryAfter
	}
	if mode == recordGlobal {
		checks = checks[3:]
	}
	if mode != recordNone {
		for _, c := range checks {
			c.l.Record(c.key, now)
		}
	}
	return true, 0
}

// admitNotOnWA counts one "not on WhatsApp" answer in its own shared bucket
// and records nothing else. A full bucket refuses with the wait rounded up to
// whole seconds (minimum 1) and records nothing.
func (s *server) admitNotOnWA(now time.Time) (ok bool, retryAfter int) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	allowed, wait := s.notOnWA.Allow("all", now)
	if allowed {
		return true, 0
	}
	retryAfter = int((wait + time.Second - 1) / time.Second)
	if retryAfter < 1 {
		retryAfter = 1
	}
	return false, retryAfter
}

// ipKey is the per-IP limit key: one address for IPv4, the whole /64 for IPv6
// (one user normally owns a /64).
func ipKey(addr netip.Addr) string {
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// lookupTimeout bounds the WhatsApp lookup so lookup plus send stays under the
// 20 s HTTP write timeout and the PHP client's 20 s timeout.
var lookupTimeout = 5 * time.Second

func rateLimited(phone string, retryAfter int) outcome {
	return outcome{
		status: http.StatusTooManyRequests,
		body:   map[string]any{"error": "rate_limited", "retry_after": retryAfter},
		phone:  phone, reason: "rate limited",
	}
}

func (s *server) handleSend(ctx context.Context, body []byte, now time.Time) outcome {
	var req struct {
		Phone    string `json:"phone"`
		ClientIP string `json:"client_ip"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fail(http.StatusBadRequest, "invalid_request", "bad json", "")
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(req.ClientIP))
	if err != nil {
		return fail(http.StatusBadRequest, "invalid_request", "missing or bad client_ip", "")
	}
	phone, err := NormalizePhone(strings.TrimSpace(req.Phone), s.cfg.DefaultCountry, s.cfg.AllowedPrefixes)
	if err != nil {
		return fail(http.StatusBadRequest, "invalid_phone", err.Error(), "")
	}
	if ok, retry := s.admit(phone, ipKey(addr), now, recordNone); !ok {
		return rateLimited(phone, retry)
	}
	// The lookup runs without limitMu (a network call), so admit again below
	// to re-check and record atomically: another request may have used the
	// limits in the meantime.
	lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
	onWhatsApp, lookupErr := s.sender.Check(lookupCtx, phone)
	cancel()
	now = s.clock()
	if lookupErr == nil && !onWhatsApp {
		if ok, retry := s.admitNotOnWA(now); !ok {
			return rateLimited(phone, retry)
		}
		return fail(http.StatusBadRequest, "not_on_whatsapp", "number not on WhatsApp", phone)
	}
	mode := recordAll
	if lookupErr != nil {
		mode = recordGlobal
	}
	if ok, retry := s.admit(phone, ipKey(addr), now, mode); !ok {
		return rateLimited(phone, retry)
	}
	if lookupErr != nil {
		return fail(http.StatusBadGateway, "send_failed", "bridge lookup failed: "+lookupErr.Error(), phone)
	}
	id, code, err := s.store.Create(phone, now)
	if err != nil {
		return fail(http.StatusInternalServerError, "internal_error", "code generation failed", phone)
	}
	if err := s.sender.Send(ctx, phone, strings.ReplaceAll(s.cfg.MessageTemplate, "{code}", code)); err != nil {
		s.store.Discard(id)
		return fail(http.StatusBadGateway, "send_failed", "bridge send failed: "+err.Error(), phone)
	}
	return outcome{status: http.StatusOK, body: map[string]string{"request_id": id}, phone: phone}
}

func (s *server) handleVerify(ctx context.Context, body []byte, now time.Time) outcome {
	var req struct {
		RequestID string `json:"request_id"`
		Code      string `json:"code"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return fail(http.StatusBadRequest, "invalid_request", "bad json", "")
	}
	valid := len(req.Code) <= maxCodeLength && s.store.Verify(req.RequestID, req.Code, now)
	reason := ""
	if !valid {
		reason = "not valid"
	}
	return outcome{status: http.StatusOK, body: map[string]bool{"valid": valid}, reason: reason}
}
