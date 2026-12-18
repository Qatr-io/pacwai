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
	// SchedulerInterval is the background tick period (routines, timeout
	// sweep, dispatch). Defaults to 15s.
	SchedulerInterval time.Duration
	// RunTimeout is the per-run execution deadline: executeStage stamps
	// it at run insert and the tick's sweep times out live runs past it
	// (S5-a). Defaults to 30m.
	RunTimeout time.Duration
}

// Load reads configuration from the environment, applying defaults.
func Load() (*Config, error) {
	cfg := &Config{
		DBURL:             os.Getenv("PACWAI_DB_URL"),
		SecretKey:         os.Getenv("PACWAI_SECRET_KEY"),
		HTTPAddr:          envOr("PACWAI_HTTP_ADDR", ":8080"),
		OpenRegister:      false,
		SessionTTL:        30 * 24 * time.Hour,
		SchedulerInterval: 15 * time.Second,
		RunTimeout:        30 * time.Minute,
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
	if v := os.Getenv("PACWAI_SCHEDULER_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_SCHEDULER_INTERVAL: %w", err)
		}
		// Floor at 1s: a typo like 1ms would make every replica tick
		// continuously and hammer the database.
		if d < time.Second {
			return nil, fmt.Errorf("PACWAI_SCHEDULER_INTERVAL must be at least 1s")
		}
		cfg.SchedulerInterval = d
	}
	if v := os.Getenv("PACWAI_RUN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("PACWAI_RUN_TIMEOUT: %w", err)
		}
		// Floor at 1s: a typo like 1ms would time out every run before
		// the runner could even start it. For a real runner (S5-c K8s)
		// keep this comfortably ABOVE PACWAI_SCHEDULER_INTERVAL — a
		// deadline shorter than the tick is swept before the first
		// in-flight poll can observe it. The mock resolves in-tick and
		// is immune.
		if d < time.Second {
			return nil, fmt.Errorf("PACWAI_RUN_TIMEOUT must be at least 1s")
		}
		cfg.RunTimeout = d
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
