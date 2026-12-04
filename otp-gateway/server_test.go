package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const testSecret = "test-secret-0123456789abcdef0123456789"

type sent struct{ recipient, message string }

type fakeSender struct {
	mu       sync.Mutex
	calls    []sent
	err      error
	notOnWA  bool  // Check reports the number is not on WhatsApp
	checkErr error // Check fails
	checks   int
	onCheck  func(ctx context.Context) // runs inside Check, before it answers
}

func (f *fakeSender) Check(ctx context.Context, phone string) (bool, error) {
	f.mu.Lock()
	f.checks++
	hook, notOnWA, err := f.onCheck, f.notOnWA, f.checkErr
	f.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return !notOnWA, err
}

func (f *fakeSender) Send(ctx context.Context, recipient, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, sent{recipient, message})
	return f.err
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type harness struct {
	t      *testing.T
	h      http.Handler
	sender *fakeSender
	now    time.Time
	n      int
}

func testConfig() Config {
	return Config{
		Listen: "127.0.0.1:8090", SigningSecret: testSecret, BridgeURL: "http://127.0.0.1:8080",
		MessageTemplate: "Your code is {code}. It expires soon.", DefaultCountry: "27",
		AllowedPrefixes: []string{"27"}, TTL: 5 * time.Minute, MaxAttempts: 5,
		LimitPhone15m: 3, LimitPhone24h: 10, LimitIP1h: 10, LimitGlobal1h: 200, LimitNotOnWA1h: 10,
	}
}

func newHarness(t *testing.T, mod func(*Config)) *harness {
	cfg := testConfig()
	if mod != nil {
		mod(&cfg)
	}
	hr := &harness{t: t, sender: &fakeSender{}, now: time.Unix(1700000000, 0)}
	hr.h = NewServer(cfg, hr.sender, func() time.Time { return hr.now })
	return hr
}

func (hr *harness) do(method, path string, body []byte, sign bool) *httptest.ResponseRecorder {
	hr.n++
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if sign {
		ts := fmt.Sprint(hr.now.Unix())
		nonce := fmt.Sprintf("nonce%012d", hr.n)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Nonce", nonce)
		req.Header.Set("X-Signature", Sign(testSecret, ts, nonce, method, strings.SplitN(path, "?", 2)[0], body))
	}
	rec := httptest.NewRecorder()
	hr.h.ServeHTTP(rec, req)
	return rec
}

func (hr *harness) send(phone, ip string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"phone": phone, "client_ip": ip})
	return hr.do("POST", "/v1/otp/send", b, true)
}

// sendConcurrent is send without touching the harness's shared nonce counter.
func (hr *harness) sendConcurrent(phone, ip string, n int) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"phone": phone, "client_ip": ip})
	ts := fmt.Sprint(hr.now.Unix())
	nonce := fmt.Sprintf("conc%012d", n)
	req := httptest.NewRequest("POST", "/v1/otp/send", bytes.NewReader(b))
	req.Header.Set("X-Timestamp", ts)
	req.Header.Set("X-Nonce", nonce)
	req.Header.Set("X-Signature", Sign(testSecret, ts, nonce, "POST", "/v1/otp/send", b))
	rec := httptest.NewRecorder()
	hr.h.ServeHTTP(rec, req)
	return rec
}

func (hr *harness) verify(id, code string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"request_id": id, "code": code})
	return hr.do("POST", "/v1/otp/verify", b, true)
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return m
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d, body %s", rec.Code, status, rec.Body.String())
	}
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	wantStatus(t, rec, status)
	if m := decode(t, rec); m["error"] != code {
		t.Fatalf("body %s, want error %s", rec.Body.String(), code)
	}
}

func TestSendHappyPath(t *testing.T) {
	hr := newHarness(t, nil)
	rec := hr.send("082 123 4567", "203.0.113.7")
	wantStatus(t, rec, 200)
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	id, _ := decode(t, rec)["request_id"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("request_id %q", id)
	}
	if hr.sender.count() != 1 || hr.sender.calls[0].recipient != "27821234567" {
		t.Fatalf("calls %+v", hr.sender.calls)
	}
	m := regexp.MustCompile(`^Your code is (\d{6})\. It expires soon\.$`).FindStringSubmatch(hr.sender.calls[0].message)
	if m == nil {
		t.Fatalf("message %q", hr.sender.calls[0].message)
	}
	if v := decode(t, hr.verify(id, m[1])); v["valid"] != true {
		t.Fatalf("verify %v", v)
	}
}

func TestUnsignedRejected(t *testing.T) {
	hr := newHarness(t, nil)
	for _, p := range []string{"/v1/otp/send", "/v1/otp/verify"} {
		rec := hr.do("POST", p, []byte(`{"phone":"0821234567","client_ip":"203.0.113.7"}`), false)
		wantStatus(t, rec, 401)
		if strings.TrimSpace(rec.Body.String()) != `{"error":"unauthorized"}` {
			t.Fatalf("%s body %q", p, rec.Body.String())
		}
	}
	if hr.sender.count() != 0 {
		t.Fatal("sender called")
	}
}

func TestBadSignatureRejected(t *testing.T) {
	hr := newHarness(t, nil)
	body := []byte(`{"phone":"0821234567","client_ip":"203.0.113.7"}`)
	req := httptest.NewRequest("POST", "/v1/otp/send", bytes.NewReader(body))
	req.Header.Set("X-Timestamp", fmt.Sprint(hr.now.Unix()))
	req.Header.Set("X-Nonce", "abcdefghij0123456")
	req.Header.Set("X-Signature", strings.Repeat("0", 64))
	rec := httptest.NewRecorder()
	hr.h.ServeHTTP(rec, req)
	wantError(t, rec, 401, "unauthorized")
	if hr.sender.count() != 0 {
		t.Fatal("sender called")
	}
}

func TestSignatureCoversPathWithoutQuery(t *testing.T) {
	hr := newHarness(t, nil)
	b := []byte(`{"phone":"0821234567","client_ip":"203.0.113.7"}`)
	wantStatus(t, hr.do("POST", "/v1/otp/send?x=1", b, true), 200)
}

func TestBodyTooLarge(t *testing.T) {
	hr := newHarness(t, nil)
	wantError(t, hr.do("POST", "/v1/otp/send", bytes.Repeat([]byte("a"), 4097), true), 413, "request_too_large")
	// the cap applies before the signature check, so an unsigned oversize body is 413 too
	wantStatus(t, hr.do("POST", "/v1/otp/send", bytes.Repeat([]byte("a"), 4097), false), 413)
	if hr.sender.count() != 0 {
		t.Fatal("sender called")
	}
}

func TestInvalidPhone(t *testing.T) {
	hr := newHarness(t, nil)
	for _, p := range []string{"abc", "123", "+441234567890", ""} {
		wantError(t, hr.send(p, "203.0.113.7"), 400, "invalid_phone")
	}
	if hr.sender.count() != 0 {
		t.Fatal("sender called")
	}
}

func TestPhoneWhitespaceTrimmedAndNormalisedPassedToStore(t *testing.T) {
	hr := newHarness(t, nil)
	wantStatus(t, hr.send("  0821234567\n", "203.0.113.7"), 200)
	// same phone typed differently counts against the same limit
	wantStatus(t, hr.send("+27 82-123 4567", "203.0.113.7"), 200)
	wantStatus(t, hr.send("0027821234567", "203.0.113.7"), 200)
	wantStatus(t, hr.send("(082) 123 4567", "203.0.113.7"), 429)
}

func TestMissingClientIP(t *testing.T) {
	hr := newHarness(t, nil)
	wantError(t, hr.send("0821234567", ""), 400, "invalid_request")
	wantError(t, hr.send("0821234567", "not an ip"), 400, "invalid_request")
	wantError(t, hr.do("POST", "/v1/otp/send", []byte(`{nope`), true), 400, "invalid_request")
	if hr.sender.count() != 0 {
		t.Fatal("sender called")
	}
}

func TestPhoneLimit(t *testing.T) {
	hr := newHarness(t, nil)
	for i := 0; i < 3; i++ {
		wantStatus(t, hr.send("0821234567", fmt.Sprintf("203.0.113.%d", i+1)), 200)
	}
	rec := hr.send("0821234567", "203.0.113.50")
	wantStatus(t, rec, 429)
	ra, ok := decode(t, rec)["retry_after"].(float64)
	if !ok || ra <= 0 || ra != float64(int(ra)) {
		t.Fatalf("retry_after %v", decode(t, rec)["retry_after"])
	}
	if hr.sender.count() != 3 {
		t.Fatalf("sender calls %d", hr.sender.count())
	}
}

func TestRetryAfterRoundsUp(t *testing.T) {
	hr := newHarness(t, nil)
	for i := 0; i < 3; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.1"), 200)
		hr.now = hr.now.Add(time.Second)
	}
	// oldest hit was 3 s ago, window 15 min
	rec := hr.send("0821234567", "203.0.113.1")
	wantStatus(t, rec, 429)
	if ra := decode(t, rec)["retry_after"]; ra != float64(15*60-3) {
		t.Fatalf("retry_after %v", ra)
	}
}

func TestPhone24hLimit(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitPhone24h = 4 })
	for i := 0; i < 4; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.1"), 200)
		hr.now = hr.now.Add(16 * time.Minute) // clears the 15 minute window each time
	}
	wantStatus(t, hr.send("0821234567", "203.0.113.1"), 429)
}

func TestIPLimit(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitIP1h = 10 })
	for i := 0; i < 10; i++ {
		wantStatus(t, hr.send(fmt.Sprintf("08212345%02d", i), "203.0.113.7"), 200)
	}
	wantStatus(t, hr.send("0829999999", "203.0.113.7"), 429)
	wantStatus(t, hr.send("0829999999", "203.0.113.8"), 200)
}

func TestGlobalLimit(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitGlobal1h = 5 })
	for i := 0; i < 5; i++ {
		wantStatus(t, hr.send(fmt.Sprintf("08212345%02d", i), fmt.Sprintf("203.0.113.%d", i+1)), 200)
	}
	wantStatus(t, hr.send("0829999999", "203.0.113.99"), 429)
}

func TestRefusedRequestRecordsNothing(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitGlobal1h = 4 })
	// exhaust the phone limit: 3 sends count 3 globally
	for i := 0; i < 3; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.1"), 200)
	}
	// ten refused attempts on the phone limit must not eat the global or IP budget
	for i := 0; i < 10; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.2"), 429)
	}
	wantStatus(t, hr.send("0820000001", "203.0.113.2"), 200) // 4th global
	wantStatus(t, hr.send("0820000002", "203.0.113.2"), 429) // global exhausted
}

func TestSenderFailure(t *testing.T) {
	hr := newHarness(t, nil)
	hr.sender.err = errors.New("bridge down")
	rec := hr.send("0821234567", "203.0.113.7")
	wantError(t, rec, 502, "send_failed")
	if hr.sender.count() != 1 {
		t.Fatalf("calls %d", hr.sender.count())
	}
	// the failed attempt counted: two more sends reach 3, the fourth is limited
	wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	wantStatus(t, hr.send("0821234567", "203.0.113.7"), 429)
}

func TestSenderFailureStoresNoCode(t *testing.T) {
	hr := newHarness(t, nil)
	hr.sender.err = errors.New("bridge down")
	wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	st := hr.h.(*server).store
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.entries) != 0 || len(st.byPhone) != 0 {
		t.Fatalf("failed send left a pending code: %d entries", len(st.entries))
	}
}

func TestServerVerifyUnknownID(t *testing.T) {
	hr := newHarness(t, nil)
	rec := hr.verify("ffffffffffffffffffffffffffffffff", "123456")
	wantStatus(t, rec, 200)
	if strings.TrimSpace(rec.Body.String()) != `{"valid":false}` {
		t.Fatalf("body %q", rec.Body.String())
	}
}

func TestVerifyOverlongCodeDoesNotBurnAttempts(t *testing.T) {
	hr := newHarness(t, nil)
	rec := hr.send("0821234567", "203.0.113.7")
	id := decode(t, rec)["request_id"].(string)
	code := regexp.MustCompile(`\d{6}`).FindString(hr.sender.calls[0].message)
	for i := 0; i < 10; i++ {
		hr.verify(id, strings.Repeat("9", 33))
	}
	if v := decode(t, hr.verify(id, code)); v["valid"] != true {
		t.Fatalf("overlong codes consumed attempts: %v", v)
	}
}

func TestVerifyBadJSON(t *testing.T) {
	hr := newHarness(t, nil)
	wantError(t, hr.do("POST", "/v1/otp/verify", []byte(`{nope`), true), 400, "invalid_request")
}

func TestHealthz(t *testing.T) {
	hr := newHarness(t, nil)
	wantStatus(t, hr.do("GET", "/healthz", nil, false), 200)
}

func TestWrongMethod(t *testing.T) {
	hr := newHarness(t, nil)
	wantStatus(t, hr.do("GET", "/v1/otp/send", nil, true), 405)
	wantStatus(t, hr.do("GET", "/v1/otp/verify", nil, true), 405)
}

func TestUnknownPath(t *testing.T) {
	hr := newHarness(t, nil)
	wantStatus(t, hr.do("POST", "/nope", []byte(`{}`), true), 404)
}

func TestHangingBridgeGives502AndCounts(t *testing.T) {
	done := make(chan struct{})
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/check-number" { // the lookup answers; only the send hangs
			_, _ = w.Write([]byte(`{"on_whatsapp":true}`))
			return
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}))
	defer stub.Close()
	defer close(done)

	now := time.Unix(1700000000, 0)
	h := NewServer(testConfig(), NewBridge(stub.URL, 200*time.Millisecond), func() time.Time { return now })
	do := func(n int) *httptest.ResponseRecorder {
		body := []byte(`{"phone":"0821234567","client_ip":"203.0.113.7"}`)
		ts, nonce := fmt.Sprint(now.Unix()), fmt.Sprintf("hang%012d", n)
		req := httptest.NewRequest("POST", "/v1/otp/send", bytes.NewReader(body))
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Nonce", nonce)
		req.Header.Set("X-Signature", Sign(testSecret, ts, nonce, "POST", "/v1/otp/send", body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	start := time.Now()
	for i := 0; i < 3; i++ {
		wantError(t, do(i), 502, "send_failed")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %v", el)
	}
	wantStatus(t, do(3), 429)
	st := h.(*server).store
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.entries) != 0 {
		t.Fatalf("%d codes stored", len(st.entries))
	}
}

func TestEveryRequestLogsExactlyOneLine(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	hr := newHarness(t, nil)
	hr.do("GET", "/healthz", nil, false)
	hr.do("POST", "/nope", []byte(`{}`), true)
	hr.send("0821234567", "203.0.113.7")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d: %q", len(lines), buf.String())
	}
	for i, want := range []string{`path="/healthz" status=200`, `path="/nope" status=404`, `path="/v1/otp/send" status=200 phone=*******4567`} {
		if !strings.Contains(lines[i], want) {
			t.Fatalf("line %d %q lacks %q", i, lines[i], want)
		}
	}
	if strings.Contains(buf.String(), "27821234567") {
		t.Fatal("full phone logged")
	}
}

func TestLogLineCannotBeForgedThroughPath(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	hr := newHarness(t, nil)
	hr.do("GET", "/x%0apath=/forged", nil, false)
	if n := len(strings.Split(strings.TrimSpace(buf.String()), "\n")); n != 1 {
		t.Fatalf("want 1 log line, got %d: %q", n, buf.String())
	}
}

func TestRetryAfterIsTheLargestRefusingWait(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitPhone15m = 1; c.LimitPhone24h = 1 })
	wantStatus(t, hr.send("0821234567", "203.0.113.1"), 200)
	hr.now = hr.now.Add(time.Minute)
	rec := hr.send("0821234567", "203.0.113.1")
	wantStatus(t, rec, 429)
	if ra := decode(t, rec)["retry_after"]; ra != float64(24*3600-60) {
		t.Fatalf("retry_after %v, want the 24h wait %d", ra, 24*3600-60)
	}
}

func TestIPv6LimitIsPerSlash64(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitIP1h = 2 })
	wantStatus(t, hr.send("0820000001", "2001:db8:1:2::1"), 200)
	wantStatus(t, hr.send("0820000002", "2001:db8:1:2:ffff::9"), 200)
	wantStatus(t, hr.send("0820000003", "2001:db8:1:2:1234::5"), 429) // same /64
	wantStatus(t, hr.send("0820000003", "2001:db8:1:3::1"), 200)      // different /64
}

func TestNotOnWhatsAppIsRefusedWithoutSendOrCode(t *testing.T) {
	hr := newHarness(t, nil)
	hr.sender.notOnWA = true
	wantError(t, hr.send("0821234567", "203.0.113.7"), 400, "not_on_whatsapp")
	if hr.sender.count() != 0 {
		t.Fatalf("send called %d times for a number not on WhatsApp", hr.sender.count())
	}
	st := hr.h.(*server).store
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.entries) != 0 || len(st.byPhone) != 0 {
		t.Fatalf("refusal left a pending code: %d entries", len(st.entries))
	}
}

func TestNotOnWhatsAppLeavesPhoneAndIPLimitsUntouched(t *testing.T) {
	hr := newHarness(t, nil)
	hr.sender.notOnWA = true
	// More refusals than the phone limit (3) and the same IP.
	for i := 0; i < 4; i++ {
		wantError(t, hr.send("0821234567", "203.0.113.7"), 400, "not_on_whatsapp")
	}
	hr.sender.notOnWA = false
	// All three real sends for that phone must still work, then the limit applies.
	for i := 0; i < 3; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.7"), 200)
	}
	wantError(t, hr.send("0821234567", "203.0.113.7"), 429, "rate_limited")
}

func TestNotOnWhatsAppLeavesIPLimitUntouched(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitIP1h = 2 })
	hr.sender.notOnWA = true
	for _, p := range []string{"0821111111", "0822222222", "0823333333"} {
		wantError(t, hr.send(p, "203.0.113.7"), 400, "not_on_whatsapp")
	}
	hr.sender.notOnWA = false
	wantStatus(t, hr.send("0824444444", "203.0.113.7"), 200)
	wantStatus(t, hr.send("0825555555", "203.0.113.7"), 200)
	wantError(t, hr.send("0826666666", "203.0.113.7"), 429, "rate_limited")
}

func TestNotOnWhatsAppSharedBucketRefusesWhenFull(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitNotOnWA1h = 2 })
	hr.sender.notOnWA = true
	wantError(t, hr.send("0821111111", "203.0.113.7"), 400, "not_on_whatsapp")
	wantError(t, hr.send("0822222222", "203.0.113.8"), 400, "not_on_whatsapp")
	rec := hr.send("0823333333", "203.0.113.9")
	wantError(t, rec, 429, "rate_limited")
	if ra, _ := decode(t, rec)["retry_after"].(float64); ra <= 0 {
		t.Fatalf("retry_after %v, want > 0", ra)
	}
	// A number that is on WhatsApp is not affected by the full bucket.
	hr.sender.notOnWA = false
	rec = hr.send("0824444444", "203.0.113.10")
	wantStatus(t, rec, 200)
	if hr.sender.count() != 1 {
		t.Fatalf("send called %d times, want 1", hr.sender.count())
	}
}

func TestNotOnWhatsAppDoesNotUseTheGlobalSendLimit(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitNotOnWA1h = 3; c.LimitGlobal1h = 2 })
	hr.sender.notOnWA = true
	for _, p := range []string{"0821111111", "0822222222", "0823333333"} {
		wantError(t, hr.send(p, "203.0.113.7"), 400, "not_on_whatsapp")
	}
	hr.sender.notOnWA = false
	wantStatus(t, hr.send("0824444444", "203.0.113.8"), 200)
	wantStatus(t, hr.send("0825555555", "203.0.113.9"), 200)
	wantError(t, hr.send("0826666666", "203.0.113.10"), 429, "rate_limited")
}

func TestFullNotOnWhatsAppBucketRecordsNothing(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitNotOnWA1h = 1 })
	hr.sender.notOnWA = true
	wantError(t, hr.send("0821111111", "203.0.113.7"), 400, "not_on_whatsapp")
	// A refusal half an hour later must not be recorded: if it were, the
	// window would end 30 min after the first hit leaves.
	hr.now = hr.now.Add(30 * time.Minute)
	rec := hr.send("0822222222", "203.0.113.7")
	wantError(t, rec, 429, "rate_limited")
	if ra, _ := decode(t, rec)["retry_after"].(float64); ra != 1800 {
		t.Fatalf("retry_after %v, want 1800", ra)
	}
	hr.now = hr.now.Add(30 * time.Minute) // one hour after the first hit
	wantError(t, hr.send("0822222222", "203.0.113.7"), 400, "not_on_whatsapp")
}

func TestNotOnWhatsAppBucketWindowSlides(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitNotOnWA1h = 2 })
	hr.sender.notOnWA = true
	wantError(t, hr.send("0821111111", "203.0.113.7"), 400, "not_on_whatsapp")
	wantError(t, hr.send("0822222222", "203.0.113.7"), 400, "not_on_whatsapp")
	wantError(t, hr.send("0823333333", "203.0.113.7"), 429, "rate_limited")
	hr.now = hr.now.Add(time.Hour)
	wantError(t, hr.send("0823333333", "203.0.113.7"), 400, "not_on_whatsapp")
}

func TestLookupFailureGives502AndOnlyCountsGlobally(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitGlobal1h = 4 })
	hr.sender.checkErr = errors.New("bridge down")
	for i := 0; i < 3; i++ {
		wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	}
	if hr.sender.count() != 0 {
		t.Fatalf("send called %d times after a failed lookup", hr.sender.count())
	}
	hr.sender.checkErr = nil
	// Phone limit (3) untouched, global used 3 of 4: one real send fits, then global refuses.
	wantStatus(t, hr.send("0821234567", "203.0.113.7"), 200)
	wantError(t, hr.send("0821234567", "203.0.113.7"), 429, "rate_limited")
}

func TestRefusedByLimitDoesNotLookUp(t *testing.T) {
	hr := newHarness(t, nil)
	for i := 0; i < 3; i++ {
		wantStatus(t, hr.send("0821234567", "203.0.113.7"), 200)
	}
	before := hr.sender.checks
	wantError(t, hr.send("0821234567", "203.0.113.7"), 429, "rate_limited")
	if hr.sender.checks != before {
		t.Fatalf("lookup ran for a rate limited request")
	}
}

func TestLookupFailureStoresNoCode(t *testing.T) {
	hr := newHarness(t, nil)
	hr.sender.checkErr = errors.New("bridge down")
	wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	st := hr.h.(*server).store
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.entries) != 0 || len(st.byPhone) != 0 {
		t.Fatalf("failed lookup left a pending code: %d entries", len(st.entries))
	}
}

func TestSlowLookupGives502WithinTheLookupTimeout(t *testing.T) {
	if lookupTimeout > 5*time.Second {
		t.Fatalf("lookupTimeout %v leaves too little of the 20 s budget for the send", lookupTimeout)
	}
	old := lookupTimeout
	lookupTimeout = 100 * time.Millisecond
	defer func() { lookupTimeout = old }()
	hr := newHarness(t, nil)
	hr.sender.onCheck = func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
	hr.sender.checkErr = errors.New("timed out")
	start := time.Now()
	wantError(t, hr.send("0821234567", "203.0.113.7"), 502, "send_failed")
	if el := time.Since(start); el > time.Second {
		t.Fatalf("took %v", el)
	}
	if hr.sender.count() != 0 {
		t.Fatal("send called after a failed lookup")
	}
}

func TestConcurrentSendsCannotPassTheLimitDuringTheLookup(t *testing.T) {
	hr := newHarness(t, nil) // LimitPhone15m is 3
	const n = 12
	release := make(chan struct{})
	var inLookup sync.WaitGroup
	inLookup.Add(n)
	hr.sender.onCheck = func(ctx context.Context) {
		inLookup.Done()
		<-release
	}
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			// distinct IPs so only the phone limit can refuse
			codes <- hr.sendConcurrent("0821234567", fmt.Sprintf("203.0.113.%d", i+1), i).Code
		}(i)
	}
	inLookup.Wait() // every request passed the first check and is inside the lookup
	close(release)
	ok, limited := 0, 0
	for i := 0; i < n; i++ {
		switch c := <-codes; c {
		case 200:
			ok++
		case 429:
			limited++
		default:
			t.Fatalf("status %d", c)
		}
	}
	if ok != 3 || limited != n-3 {
		t.Fatalf("ok=%d limited=%d, want 3 and %d", ok, limited, n-3)
	}
	if hr.sender.count() != 3 {
		t.Fatalf("sent %d messages", hr.sender.count())
	}
}

func TestLimitsRecordAtTheTimeAfterTheLookup(t *testing.T) {
	hr := newHarness(t, func(c *Config) { c.LimitPhone15m = 1 })
	t0 := hr.now
	first := true
	hr.sender.onCheck = func(ctx context.Context) {
		if first {
			first = false
			hr.now = t0.Add(10 * time.Minute) // the lookup was slow
		}
	}
	wantStatus(t, hr.send("0821234567", "203.0.113.7"), 200)
	hr.now = t0.Add(16 * time.Minute) // 16 min after the request began, 6 after the lookup ended
	wantError(t, hr.send("0821234567", "203.0.113.7"), 429, "rate_limited")
}
