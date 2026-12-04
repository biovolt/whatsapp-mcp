package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBridgeSendRequestShape(t *testing.T) {
	var calls int
	var gotMethod, gotPath, gotCT string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotMethod, gotPath, gotCT = r.Method, r.URL.Path, r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"message":"sent"}`))
	}))
	defer srv.Close()

	if err := NewBridge(srv.URL, 2*time.Second).Send(context.Background(), "27821234567", "hello"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if calls != 1 || gotMethod != http.MethodPost || gotPath != "/api/send" {
		t.Fatalf("calls=%d method=%s path=%s", calls, gotMethod, gotPath)
	}
	if gotCT != "application/json" {
		t.Fatalf("content type %q", gotCT)
	}
	if len(gotBody) != 2 || gotBody["recipient"] != "27821234567" || gotBody["message"] != "hello" {
		t.Fatalf("body %v", gotBody)
	}
}

func TestBridgeSendFailure(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"500 success false": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"success":false,"message":"Not connected to WhatsApp"}`))
		},
		"200 success false": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"success":false,"message":"x"}`))
		},
		"200 not json": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`ok`))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			if err := NewBridge(srv.URL, 2*time.Second).Send(context.Background(), "27821234567", "hi"); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestBridgeSendTimeout(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	defer close(done)

	timeout := 200 * time.Millisecond
	start := time.Now()
	err := NewBridge(srv.URL, timeout).Send(context.Background(), "27821234567", "hi")
	if err == nil {
		t.Fatal("expected error")
	}
	if el := time.Since(start); el > timeout+time.Second {
		t.Fatalf("took %v", el)
	}
}

func TestBridgeDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if err := NewBridge(url, time.Second).Send(context.Background(), "27821234567", "hi"); err == nil {
		t.Fatal("expected error")
	}
}
