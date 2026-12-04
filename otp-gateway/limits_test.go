package main

import (
	"testing"
	"time"
)

var lt0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestLimiterAllowsUpToMax(t *testing.T) {
	l := NewLimiter(3, 15*time.Minute)
	for i := 0; i < 3; i++ {
		ok, _ := l.Allow("p", lt0.Add(time.Duration(i)*time.Minute))
		if !ok {
			t.Fatalf("hit %d should be allowed", i+1)
		}
	}
	ok, retry := l.Allow("p", lt0.Add(5*time.Minute))
	if ok {
		t.Fatal("hit 4 should be refused")
	}
	if want := 10 * time.Minute; retry != want {
		t.Fatalf("retryAfter = %v, want %v", retry, want)
	}
}

func TestLimiterSlides(t *testing.T) {
	l := NewLimiter(3, 15*time.Minute)
	for i := 0; i < 3; i++ {
		l.Allow("p", lt0)
	}
	if ok, _ := l.Allow("p", lt0.Add(14*time.Minute)); ok {
		t.Fatal("still inside window, should be refused")
	}
	if ok, _ := l.Allow("p", lt0.Add(15*time.Minute)); !ok {
		t.Fatal("first hit left the window, one more should be allowed")
	}
}

func TestLimiterKeysIndependent(t *testing.T) {
	l := NewLimiter(1, time.Hour)
	l.Allow("a", lt0)
	if ok, _ := l.Allow("a", lt0); ok {
		t.Fatal("a should be full")
	}
	if ok, _ := l.Allow("b", lt0); !ok {
		t.Fatal("b must not be blocked by a")
	}
}

func TestLimiterPrunesIdleKeys(t *testing.T) {
	l := NewLimiter(3, time.Hour)
	l.Allow("old", lt0)
	l.Allow("new", lt0.Add(2*time.Hour))
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.hits["old"]; ok {
		t.Fatal("idle key should be pruned")
	}
	if _, ok := l.hits["new"]; !ok {
		t.Fatal("active key should remain")
	}
}

func TestCheckDoesNotRecord(t *testing.T) {
	l := NewLimiter(3, time.Hour)
	for i := 0; i < 8; i++ {
		if ok, _ := l.Check("k", lt0); !ok {
			t.Fatal("Check must stay ok on a fresh key")
		}
	}
	if ok, _ := l.Allow("k", lt0); !ok {
		t.Fatal("Allow should still be ok after Check calls")
	}
}

func TestRecordCounts(t *testing.T) {
	l := NewLimiter(3, 15*time.Minute)
	for i := 0; i < 3; i++ {
		l.Record("k", lt0.Add(time.Duration(i)*time.Minute))
	}
	ok, retry := l.Check("k", lt0.Add(5*time.Minute))
	if ok {
		t.Fatal("Check should refuse after max Records")
	}
	if want := 10 * time.Minute; retry != want {
		t.Fatalf("retryAfter = %v, want %v", retry, want)
	}
}
