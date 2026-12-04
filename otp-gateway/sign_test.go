package main

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

const (
	vecSecret = "test-secret-0123456789abcdef0123456789"
	vecSig    = "7e88a2ae70799e4eeb9b99b511751f30677680b0ab269581d3aee3a03b44d1ea"
	vecBody   = `{"phone":"0821234567","client_ip":"203.0.113.7"}`
)

func TestSignMatchesVector(t *testing.T) {
	got := Sign(vecSecret, "1700000000", "n0nce123", "POST", "/v1/otp/send", []byte(vecBody))
	if got != vecSig {
		t.Fatalf("Sign = %s, want %s", got, vecSig)
	}
}

var testNow = time.Unix(1700000000, 0)

func signedHeaders(ts int64, nonce, method, path string, body []byte) http.Header {
	h := http.Header{}
	tss := strconv.FormatInt(ts, 10)
	h.Set("X-Timestamp", tss)
	h.Set("X-Nonce", nonce)
	h.Set("X-Signature", Sign(vecSecret, tss, nonce, method, path, body))
	return h
}

func TestCheckAcceptsValid(t *testing.T) {
	v := NewVerifier(vecSecret, 300*time.Second)
	h := signedHeaders(testNow.Unix(), "abcdefgh12345678", "POST", "/v1/otp/send", []byte(vecBody))
	if err := v.Check(h, "POST", "/v1/otp/send", []byte(vecBody), testNow); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
}

func TestCheckRejects(t *testing.T) {
	body := []byte(vecBody)
	good := func() http.Header {
		return signedHeaders(testNow.Unix(), "abcdefgh12345678", "POST", "/v1/otp/send", body)
	}
	cases := []struct {
		name   string
		h      http.Header
		method string
		path   string
		body   []byte
	}{
		{"missing signature", func() http.Header { h := good(); h.Del("X-Signature"); return h }(), "POST", "/v1/otp/send", body},
		{"missing timestamp", func() http.Header { h := good(); h.Del("X-Timestamp"); return h }(), "POST", "/v1/otp/send", body},
		{"missing nonce", func() http.Header { h := good(); h.Del("X-Nonce"); return h }(), "POST", "/v1/otp/send", body},
		{"wrong signature", func() http.Header { h := good(); h.Set("X-Signature", vecSig); return h }(), "POST", "/v1/otp/send", body},
		{"different body", good(), "POST", "/v1/otp/send", []byte(`{"phone":"x"}`)},
		{"different path", good(), "POST", "/v1/otp/verify", body},
		{"different method", good(), "GET", "/v1/otp/send", body},
		{"ts 301s past", signedHeaders(testNow.Unix()-301, "abcdefgh12345678", "POST", "/v1/otp/send", body), "POST", "/v1/otp/send", body},
		{"ts 301s future", signedHeaders(testNow.Unix()+301, "abcdefgh12345678", "POST", "/v1/otp/send", body), "POST", "/v1/otp/send", body},
		{"nonce too short", signedHeaders(testNow.Unix(), "abc", "POST", "/v1/otp/send", body), "POST", "/v1/otp/send", body},
		{"nonce bad chars", signedHeaders(testNow.Unix(), "bad nonce!", "POST", "/v1/otp/send", body), "POST", "/v1/otp/send", body},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := NewVerifier(vecSecret, 300*time.Second)
			if err := v.Check(c.h, c.method, c.path, c.body, testNow); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestCheckRejectsReplay(t *testing.T) {
	v := NewVerifier(vecSecret, 300*time.Second)
	body := []byte(vecBody)
	h := signedHeaders(testNow.Unix(), "abcdefgh12345678", "POST", "/v1/otp/send", body)
	if err := v.Check(h, "POST", "/v1/otp/send", body, testNow); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := v.Check(h, "POST", "/v1/otp/send", body, testNow); err == nil {
		t.Fatal("replay accepted")
	}
	h2 := signedHeaders(testNow.Unix(), "zzzzzzzz12345678", "POST", "/v1/otp/send", body)
	if err := v.Check(h2, "POST", "/v1/otp/send", body, testNow); err != nil {
		t.Fatalf("different nonce rejected: %v", err)
	}
}

func TestNonceForgottenAfterWindow(t *testing.T) {
	v := NewVerifier(vecSecret, 300*time.Second)
	body := []byte(vecBody)
	h := signedHeaders(testNow.Unix(), "abcdefgh12345678", "POST", "/v1/otp/send", body)
	if err := v.Check(h, "POST", "/v1/otp/send", body, testNow); err != nil {
		t.Fatal(err)
	}
	if v.nonceCount() != 1 {
		t.Fatalf("nonceCount = %d, want 1", v.nonceCount())
	}
	later := testNow.Add(601 * time.Second)
	h2 := signedHeaders(later.Unix(), "other12345678901", "POST", "/v1/otp/send", body)
	if err := v.Check(h2, "POST", "/v1/otp/send", body, later); err != nil {
		t.Fatal(err)
	}
	if v.nonceCount() != 1 {
		t.Fatalf("old nonce not pruned, nonceCount = %d, want 1", v.nonceCount())
	}
}
