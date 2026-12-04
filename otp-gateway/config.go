package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Listen, SigningSecret, BridgeURL, MessageTemplate, DefaultCountry   string
	AllowedPrefixes                                                     []string
	TTL                                                                 time.Duration
	MaxAttempts, LimitPhone15m, LimitPhone24h, LimitIP1h, LimitGlobal1h int
	LimitNotOnWA1h                                                      int
}

var digitsRe = regexp.MustCompile(`^[0-9]+$`)

// LoadConfig reads the OTP_* settings through getenv and validates them.
func LoadConfig(getenv func(string) string) (Config, error) {
	str := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	var firstErr error
	num := func(key string, def int) int {
		v := getenv(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s must be a positive integer", key)
			}
			return def
		}
		return n
	}

	c := Config{
		Listen:          str("OTP_LISTEN", "127.0.0.1:8090"),
		SigningSecret:   getenv("OTP_SIGNING_SECRET"),
		BridgeURL:       str("OTP_BRIDGE_URL", "http://127.0.0.1:8080"),
		MessageTemplate: getenv("OTP_MESSAGE_TEMPLATE"),
		DefaultCountry:  str("OTP_DEFAULT_COUNTRY", "27"),
		MaxAttempts:     num("OTP_MAX_ATTEMPTS", 5),
		LimitPhone15m:   num("OTP_LIMIT_PHONE_15M", 3),
		LimitPhone24h:   num("OTP_LIMIT_PHONE_24H", 10),
		LimitIP1h:       num("OTP_LIMIT_IP_1H", 10),
		LimitGlobal1h:   num("OTP_LIMIT_GLOBAL_1H", 200),
		LimitNotOnWA1h:  num("OTP_LIMIT_NOT_ON_WA_1H", 10),
	}
	if firstErr != nil {
		return Config{}, firstErr
	}
	if !strings.HasPrefix(c.Listen, "127.0.0.1:") {
		return Config{}, fmt.Errorf("OTP_LISTEN must start with 127.0.0.1:")
	}
	if len(c.SigningSecret) < 32 {
		return Config{}, fmt.Errorf("OTP_SIGNING_SECRET must be at least 32 bytes")
	}
	if strings.Contains(c.SigningSecret, "REPLACE") {
		return Config{}, fmt.Errorf("OTP_SIGNING_SECRET is still the placeholder")
	}
	if !strings.Contains(c.MessageTemplate, "{code}") {
		return Config{}, fmt.Errorf("OTP_MESSAGE_TEMPLATE must contain {code}")
	}
	if !digitsRe.MatchString(c.DefaultCountry) {
		return Config{}, fmt.Errorf("OTP_DEFAULT_COUNTRY must be digits")
	}
	for _, p := range strings.Split(str("OTP_ALLOWED_PREFIXES", "27"), ",") {
		p = strings.TrimSpace(p)
		if !digitsRe.MatchString(p) {
			return Config{}, fmt.Errorf("OTP_ALLOWED_PREFIXES must be comma-separated digits")
		}
		c.AllowedPrefixes = append(c.AllowedPrefixes, p)
	}
	c.TTL = 5 * time.Minute
	if v := getenv("OTP_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("OTP_TTL must be a positive Go duration")
		}
		c.TTL = d
	}
	return c, nil
}
