package api

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

func TestRetryIDEHandshakeTargetRetriesSessionTargetNotReady(t *testing.T) {
	wantSession := &models.AgentSession{ID: "ses_retry", Status: models.SessionRunning}
	wantTarget := runner.SessionTarget{Host: "10.0.0.8", Port: 13306}
	calls := 0

	session, target, err := retryIDEHandshakeTarget(
		context.Background(),
		time.Second,
		time.Millisecond,
		func(context.Context) (*models.AgentSession, runner.SessionTarget, error) {
			calls++
			if calls == 1 {
				return nil, runner.SessionTarget{}, fmt.Errorf("pod is starting: %w", runner.ErrSessionTargetNotReady)
			}
			return wantSession, wantTarget, nil
		},
	)

	if err != nil {
		t.Fatalf("retryIDEHandshakeTarget() error = %v, want nil", err)
	}
	if calls != 2 {
		t.Fatalf("resolver calls = %d, want 2", calls)
	}
	if session != wantSession {
		t.Fatalf("session = %v, want %v", session, wantSession)
	}
	if target != wantTarget {
		t.Fatalf("target = %+v, want %+v", target, wantTarget)
	}
}

func TestRetryIDEHandshakeTargetReturnsNonSentinelErrorImmediately(t *testing.T) {
	wantErr := errors.New("access denied")
	calls := 0

	_, _, err := retryIDEHandshakeTarget(
		context.Background(),
		time.Second,
		time.Millisecond,
		func(context.Context) (*models.AgentSession, runner.SessionTarget, error) {
			calls++
			return nil, runner.SessionTarget{}, wantErr
		},
	)

	if !errors.Is(err, wantErr) {
		t.Fatalf("retryIDEHandshakeTarget() error = %v, want %v", err, wantErr)
	}
	if calls != 1 {
		t.Fatalf("resolver calls = %d, want 1 (non-sentinel errors must not be retried)", calls)
	}
}

func TestRetryIDEHandshakeTargetTimesOutWhileTargetNotReady(t *testing.T) {
	calls := 0

	_, _, err := retryIDEHandshakeTarget(
		context.Background(),
		50*time.Millisecond,
		time.Millisecond,
		func(context.Context) (*models.AgentSession, runner.SessionTarget, error) {
			calls++
			return nil, runner.SessionTarget{}, fmt.Errorf("pod is not ready: %w", runner.ErrSessionTargetNotReady)
		},
	)

	if !errors.Is(err, runner.ErrSessionTargetNotReady) {
		t.Fatalf("retryIDEHandshakeTarget() error = %v, want errors.Is ErrSessionTargetNotReady", err)
	}
	if calls < 2 {
		t.Fatalf("resolver calls = %d, want at least 2 before timeout", calls)
	}
}

func TestRetryIDEHandshakeTargetReturnsParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0

	_, _, err := retryIDEHandshakeTarget(
		ctx,
		time.Second,
		time.Millisecond,
		func(context.Context) (*models.AgentSession, runner.SessionTarget, error) {
			calls++
			if calls == 1 {
				cancel()
				return nil, runner.SessionTarget{}, fmt.Errorf("pod is starting: %w", runner.ErrSessionTargetNotReady)
			}
			return nil, runner.SessionTarget{}, ctx.Err()
		},
	)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("retryIDEHandshakeTarget() error = %v, want errors.Is context.Canceled", err)
	}
}
