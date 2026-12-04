package main

import (
	"testing"
	"time"
)

const goodSecret = "0123456789abcdef0123456789abcdef"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func base() map[string]string {
	return map[string]string{
		"OTP_SIGNING_SECRET":   goodSecret,
		"OTP_MESSAGE_TEMPLATE": "Your code is {code}",
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(env(base()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8090" || c.BridgeURL != "http://127.0.0.1:8080" ||
		c.DefaultCountry != "27" || len(c.AllowedPrefixes) != 1 || c.AllowedPrefixes[0] != "27" ||
		c.TTL != 5*time.Minute || c.MaxAttempts != 5 || c.LimitPhone15m != 3 ||
		c.LimitPhone24h != 10 || c.LimitGlobal1h != 200 || c.LimitNotOnWA1m != 10 ||
		c.SigningSecret != goodSecret || c.MessageTemplate != "Your code is {code}" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadConfigOverrides(t *testing.T) {
	m := base()
	m["OTP_ALLOWED_PREFIXES"] = "27, 264"
	m["OTP_TTL"] = "90s"
	m["OTP_LIMIT_NOT_ON_WA_1M"] = "7"
	m["OTP_LISTEN"] = "127.0.0.1:9000"
	c, err := LoadConfig(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.AllowedPrefixes) != 2 || c.AllowedPrefixes[1] != "264" || c.TTL != 90*time.Second ||
		c.LimitNotOnWA1m != 7 || c.Listen != "127.0.0.1:9000" {
		t.Fatalf("overrides not applied: %+v", c)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	cases := map[string]func(map[string]string){
		"short secret":         func(m map[string]string) { m["OTP_SIGNING_SECRET"] = "short" },
		"missing secret":       func(m map[string]string) { delete(m, "OTP_SIGNING_SECRET") },
		"no code token":        func(m map[string]string) { m["OTP_MESSAGE_TEMPLATE"] = "no token" },
		"missing template":     func(m map[string]string) { delete(m, "OTP_MESSAGE_TEMPLATE") },
		"bind all":             func(m map[string]string) { m["OTP_LISTEN"] = "0.0.0.0:8090" },
		"zero number":          func(m map[string]string) { m["OTP_MAX_ATTEMPTS"] = "0" },
		"negative number":      func(m map[string]string) { m["OTP_LIMIT_PHONE_15M"] = "-1" },
		"non-number":           func(m map[string]string) { m["OTP_LIMIT_GLOBAL_1H"] = "abc" },
		"zero not-on-WhatsApp": func(m map[string]string) { m["OTP_LIMIT_NOT_ON_WA_1M"] = "0" },
		"bad duration":         func(m map[string]string) { m["OTP_TTL"] = "five" },
		"bad country":          func(m map[string]string) { m["OTP_DEFAULT_COUNTRY"] = "+27" },
		"bad prefix":           func(m map[string]string) { m["OTP_ALLOWED_PREFIXES"] = "27,ab" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			m := base()
			mut(m)
			if _, err := LoadConfig(env(m)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestLoadConfigRejectsPlaceholderSecret(t *testing.T) {
	m := base()
	m["OTP_SIGNING_SECRET"] = "REPLACE_WITH_RANDOM_SECRET_AT_LEAST_32_BYTES"
	if _, err := LoadConfig(env(m)); err == nil {
		t.Fatal("placeholder secret accepted")
	}
}
