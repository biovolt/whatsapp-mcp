package main

import "testing"

func TestNormalizePhone(t *testing.T) {
	ok := []string{"+27 82-123 4567", "(082) 123 4567", "0027821234567", "0821234567", "27821234567"}
	for _, in := range ok {
		got, err := NormalizePhone(in, "27", []string{"27"})
		if err != nil || got != "27821234567" {
			t.Errorf("NormalizePhone(%q) = %q, %v; want 27821234567", in, got, err)
		}
	}
	bad := []string{"", "082 123 456a", "08212", "+2782123456789012", "+44 7700 900123", "+27 82 123 4567 ext 2"}
	for _, in := range bad {
		if got, err := NormalizePhone(in, "27", []string{"27"}); err == nil {
			t.Errorf("NormalizePhone(%q) = %q, want error", in, got)
		}
	}
}
