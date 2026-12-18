// Package config loads pacwai runtime configuration from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// Config holds all runtime configuration.
type Config struct {
	// DBURL is the Postgres DSN (postgres://user:pass@host:port/db).
	DBURL string
	// SecretKey signs JWTs and encrypts stored secrets.
	SecretKey string
	// HTTPAddr is the listen address, e.g. ":8080".
	HTTPAddr string
	// OpenRegister allows self-registration after the first user exists.
	// While the instance is empty, the first user can always register
	// (bootstrap). Defaults to false — set PACWAI_OPEN_REGISTER=true to
	// keep registration open.
	OpenRegister bool
	// CookieSecure marks the session cookie Secure (set behind TLS
	// termination; keep false for plain-HTTP local dev).
	CookieSecure bool
	// SessionTTL is the JWT session lifetime.
	SessionTTL time.Duration
}

// Load reads configuration from the environment, applying defaults.
func Load() (*Config, error) {
	cfg := &Config{
		DBURL:        os.Getenv("PACWAI_DB_URL"),
		SecretKey:    os.Getenv("PACWAI_SECRET_KEY"),
		HTTPAddr:     envOr("PACWAI_HTTP_ADDR", ":8080"),
		OpenRegister: false,
		SessionTTL:   30 * 24 * time.Hour,
	}
	if v := os.Getenv("PACWAI_OPEN_REGISTER"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_OPEN_REGISTER: %w", err)
		}
		cfg.OpenRegister = b
	}
	if v := os.Getenv("PACWAI_COOKIE_SECURE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_COOKIE_SECURE: %w", err)
		}
		cfg.CookieSecure = b
	}
	if v := os.Getenv("PACWAI_SESSION_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_SESSION_TTL: %w", err)
		}
		cfg.SessionTTL = d
	}
	if cfg.DBURL == "" {
		return nil, fmt.Errorf("PACWAI_DB_URL is required")
	}
	if len(cfg.SecretKey) < 32 {
		return nil, fmt.Errorf("PACWAI_SECRET_KEY must be at least 32 chars")
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
