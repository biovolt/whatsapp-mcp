package main

import (
	"errors"
	"strings"
)

// NormalizePhone turns a typed phone number into digits only (no "+").
func NormalizePhone(raw, defaultCountry string, allowedPrefixes []string) (string, error) {
	var digits strings.Builder
	for i, r := range raw {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		case r == '+' && i == 0:
		default:
			return "", errors.New("invalid character in phone number")
		}
	}
	d := digits.String()
	if !strings.HasPrefix(raw, "+") {
		if strings.HasPrefix(d, "00") {
			d = d[2:]
		} else if strings.HasPrefix(d, "0") {
			d = defaultCountry + d[1:]
		}
	}
	if len(d) < 10 || len(d) > 15 {
		return "", errors.New("phone number must be 10 to 15 digits")
	}
	for _, p := range allowedPrefixes {
		if strings.HasPrefix(d, p) {
			return d, nil
		}
	}
	return "", errors.New("phone number prefix not allowed")
}
