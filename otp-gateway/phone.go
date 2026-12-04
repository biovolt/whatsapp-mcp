package main

import (
	"errors"
	"strings"
	"unicode"
)

// NormalizePhone turns a typed phone number into digits only (no "+").
func NormalizePhone(raw, defaultCountry string, allowedPrefixes []string) (string, error) {
	var digits strings.Builder
	plus := false
	for _, r := range raw {
		switch {
		case unicode.Is(unicode.Cf, r): // invisible direction marks from copy and paste
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case unicode.IsSpace(r) || r == '-' || r == '(' || r == ')' || r == '.':
		case r == '+' && digits.Len() == 0 && !plus:
			plus = true
		default:
			return "", errors.New("invalid character in phone number")
		}
	}
	d := digits.String()
	if !plus {
		if strings.HasPrefix(d, "00") {
			d = d[2:]
		} else if strings.HasPrefix(d, "0") {
			d = defaultCountry + d[1:]
		}
	}
	p := ""
	for _, c := range allowedPrefixes {
		if strings.HasPrefix(d, c) && len(c) > len(p) { // longest allowed prefix wins
			p = c
		}
	}
	if p != "" {
		if p == "27" {
			d = p + strings.TrimPrefix(d[len(p):], "0") // drop the trunk zero, as in +27 (0)82
			if len(d) != 11 {
				return "", errors.New("South African numbers must be 11 digits with the country code")
			}
		} else if len(d) < 10 || len(d) > 15 {
			return "", errors.New("phone number must be 10 to 15 digits")
		}
		return d, nil
	}
	if len(d) < 10 || len(d) > 15 {
		return "", errors.New("phone number must be 10 to 15 digits")
	}
	return "", errors.New("phone number prefix not allowed")
}
