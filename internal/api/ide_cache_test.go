package api

import (
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/runner"
)

func TestIDETargetCacheSweepsExpiredGenerationsOnWrite(t *testing.T) {
	now := time.Date(2026, time.December, 21, 12, 0, 0, 0, time.UTC)
	cache := newIDETargetCache(time.Second)
	cache.now = func() time.Time { return now }
	cache.put("old-generation", runner.SessionTarget{Host: "10.0.0.8", Port: 3000})
	now = now.Add(2 * time.Second)
	cache.put("new-generation", runner.SessionTarget{Host: "10.0.0.9", Port: 3000})
	if len(cache.entries) != 1 {
		t.Fatalf("cache entries after sweep = %d, want 1", len(cache.entries))
	}
	if _, ok := cache.entries["old-generation"]; ok {
		t.Fatal("expired generation was retained after a write")
	}
}

func TestIDETargetCacheExpiresAndInvalidates(t *testing.T) {
	now := time.Date(2026, time.December, 21, 12, 0, 0, 0, time.UTC)
	cache := newIDETargetCache(time.Second)
	cache.now = func() time.Time { return now }
	want := runner.SessionTarget{Host: "10.0.0.8", Port: 3000}
	cache.put("session-generation", want)
	if got, ok := cache.get("session-generation"); !ok || got != want {
		t.Fatalf("fresh cache get = (%+v, %v), want (%+v, true)", got, ok, want)
	}
	cache.invalidate("session-generation")
	if _, ok := cache.get("session-generation"); ok {
		t.Fatal("invalidated target remained in cache")
	}
	cache.put("session-generation", want)
	now = now.Add(time.Second)
	if _, ok := cache.get("session-generation"); ok {
		t.Fatal("target remained in cache at its expiry")
	}
}
