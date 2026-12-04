package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"
)

var t0 = time.Unix(1700000000, 0)

const testTTL = 5 * time.Minute

// fixedRand yields bytes that make rand.Int(r, 1000000) return the given code
// (it reads 3 bytes), followed by 16 bytes for the request id. One Create only.
func fixedRand(code int) *bytes.Reader {
	b := []byte{byte(code >> 16), byte(code >> 8), byte(code)}
	b = append(b, bytes.Repeat([]byte{0xAB}, 16)...)
	return bytes.NewReader(b)
}

func TestCreateCodeFormat(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	idRe := regexp.MustCompile(`^[0-9a-f]{32}$`)
	codeRe := regexp.MustCompile(`^[0-9]{6}$`)
	id1, c1, err := s.Create("27821234567", t0)
	if err != nil {
		t.Fatal(err)
	}
	id2, _, err := s.Create("27821234568", t0)
	if err != nil {
		t.Fatal(err)
	}
	if !codeRe.MatchString(c1) {
		t.Errorf("code %q", c1)
	}
	if !idRe.MatchString(id1) || !idRe.MatchString(id2) {
		t.Errorf("ids %q %q", id1, id2)
	}
	if id1 == id2 {
		t.Error("ids equal")
	}
}

func TestCreateZeroPadsCode(t *testing.T) {
	s := NewStore(testTTL, 5, fixedRand(42))
	_, code, err := s.Create("27821234567", t0)
	if err != nil {
		t.Fatal(err)
	}
	if code != "000042" {
		t.Errorf("code %q", code)
	}
}

func TestVerifyCorrectOnce(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	id, code, _ := s.Create("27821234567", t0)
	if !s.Verify(id, code, t0) {
		t.Fatal("first verify should pass")
	}
	if s.Verify(id, code, t0) {
		t.Fatal("second verify should fail")
	}
}

func TestVerifyAcceptsSpaces(t *testing.T) {
	for _, in := range []string{"123 456", " 123456 "} {
		s := NewStore(testTTL, 5, fixedRand(123456))
		id, code, _ := s.Create("27821234567", t0)
		if code != "123456" {
			t.Fatalf("code %q", code)
		}
		if !s.Verify(id, in, t0) {
			t.Errorf("%q rejected", in)
		}
	}
}

func TestVerifyWrongCode(t *testing.T) {
	s := NewStore(testTTL, 5, fixedRand(123456))
	id, _, _ := s.Create("27821234567", t0)
	if s.Verify(id, "654321", t0) {
		t.Fatal("wrong code accepted")
	}
}

func TestVerifyExpired(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	id, code, _ := s.Create("27821234567", t0)
	if s.Verify(id, code, t0.Add(testTTL+time.Second)) {
		t.Fatal("expired code accepted")
	}
}

func TestVerifyAttemptsLimit(t *testing.T) {
	s := NewStore(testTTL, 5, fixedRand(123456))
	id, code, _ := s.Create("27821234567", t0)
	for i := 0; i < 5; i++ {
		if s.Verify(id, "000000", t0) {
			t.Fatal("wrong code accepted")
		}
	}
	if s.Verify(id, code, t0) {
		t.Fatal("correct code accepted after 5 wrong attempts")
	}
}

func TestVerifyCorrectOnFifthAttempt(t *testing.T) {
	s := NewStore(testTTL, 5, fixedRand(123456))
	id, code, _ := s.Create("27821234567", t0)
	for i := 0; i < 4; i++ {
		s.Verify(id, "000000", t0)
	}
	if !s.Verify(id, code, t0) {
		t.Fatal("fifth attempt should still be allowed")
	}
}

func TestVerifyUnknownID(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	if s.Verify("deadbeef", "123456", t0) {
		t.Fatal("unknown id accepted")
	}
}

func TestDiscard(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	id, code, _ := s.Create("27821234567", t0)
	s.Discard(id)
	if s.Verify(id, code, t0) {
		t.Fatal("discarded id accepted")
	}
	s.Discard("unknown") // must not panic
}

func TestNewCodeReplacesOld(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	id1, c1, _ := s.Create("27821234567", t0)
	id2, c2, _ := s.Create("27821234567", t0)
	if s.Verify(id1, c1, t0) {
		t.Fatal("older id still valid")
	}
	if !s.Verify(id2, c2, t0) {
		t.Fatal("newest id rejected")
	}
}

func TestStoreHoldsNoPlainCode(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	id, code, _ := s.Create("27821234567", t0)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	if e == nil {
		t.Fatal("entry missing")
	}
	v := reflect.ValueOf(*e)
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		name := v.Type().Field(i).Name
		switch f.Kind() {
		case reflect.String:
			if f.String() == code {
				t.Errorf("field %s holds the plain code", name)
			}
		case reflect.Array, reflect.Slice:
			var raw []byte
			for j := 0; j < f.Len(); j++ {
				if f.Index(j).Kind() == reflect.Uint8 {
					raw = append(raw, byte(f.Index(j).Uint()))
				}
			}
			if string(raw) == code {
				t.Errorf("field %s holds the plain code", name)
			}
		}
	}
}

func TestExpiredEntriesPruned(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	old, _, _ := s.Create("27821234567", t0)
	s.Create("27829999999", t0.Add(testTTL+time.Second))
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[old]; ok {
		t.Error("expired entry not pruned")
	}
	if len(s.entries) != 1 || len(s.byPhone) != 1 {
		t.Errorf("entries=%d byPhone=%d", len(s.entries), len(s.byPhone))
	}
}

func TestConcurrentUse(t *testing.T) {
	s := NewStore(testTTL, 5, rand.Reader)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, code, err := s.Create(fmt.Sprintf("2782000%04d", i), t0)
			if err != nil {
				t.Error(err)
				return
			}
			if !s.Verify(id, code, t0) {
				t.Error("verify failed")
			}
		}(i)
	}
	wg.Wait()
}
