package main

import "testing"

func TestNormalizePhone(t *testing.T) {
	ok := []string{"+27 82-123 4567", "(082) 123 4567", "0027821234567", "0821234567", "27821234567", "+27 (0)82 123 4567", "+27 082 123 4567", "\u202a082 123 4567\u202c", "082\u00a0123\u00a04567", "\u200e+27 82 123 4567"}
	for _, in := range ok {
		got, err := NormalizePhone(in, "27", []string{"27"})
		if err != nil || got != "27821234567" {
			t.Errorf("NormalizePhone(%q) = %q, %v; want 27821234567", in, got, err)
		}
	}
	bad := []string{"", "082 123 456a", "08212", "+2782123456789012", "+44 7700 900123", "+27 82 123 4567 ext 2", "082 123 456", "27 82 123 45678901"}
	for _, in := range bad {
		if got, err := NormalizePhone(in, "27", []string{"27"}); err == nil {
			t.Errorf("NormalizePhone(%q) = %q, want error", in, got)
		}
	}
}

func TestNormalizePhoneLengthForOtherPrefix(t *testing.T) {
	prefixes := []string{"27", "264"}
	for _, in := range []string{"+264" + "1234567", "+264" + "123456789012"} { // 10 and 15 digits
		if got, err := NormalizePhone(in, "27", prefixes); err != nil || got != in[1:] {
			t.Errorf("NormalizePhone(%q) = %q, %v; want accepted", in, got, err)
		}
	}
	for _, in := range []string{"+264" + "123456", "+264" + "1234567890123"} { // 9 and 16 digits
		if got, err := NormalizePhone(in, "27", prefixes); err == nil {
			t.Errorf("NormalizePhone(%q) = %q, want error", in, got)
		}
	}
}

func TestNormalizePhoneKeepsZeroAfterNonSouthAfricanPrefix(t *testing.T) {
	got, err := NormalizePhone("+39 06 1234 5678", "27", []string{"39"})
	if err != nil || got != "390612345678" {
		t.Errorf("got %q, %v; want 390612345678", got, err)
	}
}

func TestNormalizePhoneLongestAllowedPrefixWins(t *testing.T) {
	prefixes := []string{"2", "27"}
	if got, err := NormalizePhone("+27 82 123 45678", "27", prefixes); err == nil {
		t.Errorf("12 digit 27 number accepted as %q; want rejection", got)
	}
	if got, err := NormalizePhone("+27 82 123 4567", "27", prefixes); err != nil || got != "27821234567" {
		t.Errorf("got %q, %v; want 27821234567", got, err)
	}
}
