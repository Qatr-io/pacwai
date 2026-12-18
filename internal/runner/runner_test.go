package runner

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
)

// The compile-time assertion fails the build the moment Mock drifts from
// the Runner interface. It is the first RED of the S5-a slice: the async
// Start/Poll contract is pinned here before the implementation exists.
var _ Runner = (*Mock)(nil)

// stageArtifactKeys pins the required artifact key per stage, written out
// independently of the implementation (same pattern as the domain's
// specArtifactKeys): every stage's success artifact carries its mapped key
// with a non-empty string value.
var stageArtifactKeys = map[string]string{
	models.StageIdeate:  "specification_md",
	models.StagePlan:    "plan_md",
	models.StageExecute: "summary",
	models.StageReview:  "summary",
	models.StageMerge:   "summary",
}

// TestMockStartPollSuccess pins the happy-path async contract for every
// stage in models.Stages: Start accepts the work and returns nil (the run
// row already exists in the DB), then Poll reports OutcomeSucceeded with
// the stage's required artifact key present and a non-empty string value.
func TestMockStartPollSuccess(t *testing.T) {
	m := NewMock()
	ctx := context.Background()
	for _, stage := range models.Stages {
		t.Run(stage, func(t *testing.T) {
			req := Request{
				RunID:     "run_" + stage,
				SeedID:    "seed_" + stage,
				ProjectID: "proj",
				Stage:     stage,
				Attempt:   1,
				SeedTitle: "T",
			}
			if err := m.Start(ctx, req); err != nil {
				t.Fatalf("Start(%s) = %v, want nil", stage, err)
			}
			outcome, out, err := m.Poll(ctx, req.RunID)
			if err != nil {
				t.Fatalf("Poll(%s) = %v, want nil", req.RunID, err)
			}
			if outcome != OutcomeSucceeded {
				t.Fatalf("Poll(%s) outcome = %d, want OutcomeSucceeded", req.RunID, outcome)
			}
			key := stageArtifactKeys[stage]
			s, ok := out[key].(string)
			if !ok || s == "" {
				t.Errorf("Poll(%s): artifact key %q missing or empty: %v", req.RunID, key, out)
			}
		})
	}
}

// TestMockFailMarkerViaPoll pins the fail-marker contract under the async
// interface: a body containing "[mock-fail:<stage>:<n>]" fails the first n
// attempts of that stage, but the failure is delivered by Poll (OutcomeFailed
// + a non-nil error mentioning the stage, nil artifact) — never by Start,
// which must return nil for any accepted request even when the outcome will
// be a failure. Attempt n+1 succeeds. The marker is stage-scoped: a marker
// for "execute" does not fail "review".
//
// All execute attempts reuse one RunID, which additionally pins the
// re-Start semantics: re-Starting the same RunID overwrites the stored
// outcome (last write wins) and returns no error.
func TestMockFailMarkerViaPoll(t *testing.T) {
	m := NewMock()
	ctx := context.Background()
	req := Request{
		RunID:      "run_fail",
		Stage:      models.StageExecute,
		SeedTitle:  "T",
		SeedBodyMD: "prefix [mock-fail:execute:2] suffix",
	}
	// Attempts 1 and 2 (<= n) fail via Poll, not via Start.
	for attempt := 1; attempt <= 2; attempt++ {
		req.Attempt = attempt
		if err := m.Start(ctx, req); err != nil {
			t.Fatalf("attempt %d: Start = %v, want nil even when the outcome will fail", attempt, err)
		}
		outcome, out, err := m.Poll(ctx, req.RunID)
		if outcome != OutcomeFailed {
			t.Errorf("attempt %d: outcome = %d, want OutcomeFailed", attempt, outcome)
		}
		if err == nil {
			t.Errorf("attempt %d: Poll error = nil, want forced failure", attempt)
		} else if !strings.Contains(err.Error(), models.StageExecute) {
			t.Errorf("attempt %d: error %q does not mention stage %q", attempt, err, models.StageExecute)
		}
		if out != nil {
			t.Errorf("attempt %d: artifact = %v, want nil on failure", attempt, out)
		}
	}
	// Attempt 3 (n+1) succeeds: the re-Start overwrote the stored failure.
	req.Attempt = 3
	if err := m.Start(ctx, req); err != nil {
		t.Fatalf("attempt 3: Start = %v, want nil", err)
	}
	outcome, out, err := m.Poll(ctx, req.RunID)
	if err != nil {
		t.Fatalf("attempt 3: Poll = %v, want success", err)
	}
	if outcome != OutcomeSucceeded {
		t.Errorf("attempt 3: outcome = %d, want OutcomeSucceeded", outcome)
	}
	if s, ok := out["summary"].(string); !ok || s == "" {
		t.Errorf("attempt 3: artifact key \"summary\" missing or empty: %v", out)
	}

	// The marker is stage-scoped: the same body with Stage=review is
	// unaffected by the execute marker.
	reviewReq := req
	reviewReq.RunID = "run_review"
	reviewReq.Stage = models.StageReview
	reviewReq.Attempt = 1
	if err := m.Start(ctx, reviewReq); err != nil {
		t.Fatalf("review: Start = %v, want nil", err)
	}
	outcome, _, err = m.Poll(ctx, reviewReq.RunID)
	if err != nil {
		t.Errorf("review stage: Poll = %v, want success (marker is stage-scoped)", err)
	}
	if outcome != OutcomeSucceeded {
		t.Errorf("review stage: outcome = %d, want OutcomeSucceeded", outcome)
	}

	// Pure-helper pins carried over from the S4 tests: zero counts and
	// non-matching bodies never fail an attempt.
	if n := failAttempts("[mock-fail:execute:0]", "execute"); n != 0 {
		t.Errorf("zero marker: failAttempts = %d, want 0", n)
	}
	if n := failAttempts("no marker here", "execute"); n != 0 {
		t.Errorf("non-matching body: failAttempts = %d, want 0", n)
	}
}

// TestMockPollUnknownRun pins the unknown-runID contract: Polling a runID
// that was never Started (or whose state was lost, e.g. after a restart)
// must return a non-nil error, and the Outcome must NOT be
// OutcomeSucceeded. Deliberately not over-pinned beyond that: the engine
// treats poll errors as transient and a deadline sweep is the safety net,
// so the exact outcome value for the error case is an implementation
// choice.
func TestMockPollUnknownRun(t *testing.T) {
	m := NewMock()
	outcome, _, err := m.Poll(context.Background(), "run_missing")
	if err == nil {
		t.Error("Poll(run_missing) = nil error, want error for unknown runID")
	}
	if outcome == OutcomeSucceeded {
		t.Error("Poll(run_missing) = OutcomeSucceeded, want a non-success outcome")
	}
}

// TestMockPollIdempotent pins the poll contract: the engine calls Poll
// every tick until a terminal outcome, so repeated Polls of the same
// started runID must return the same Outcome and equivalent artifact
// content (reflect.DeepEqual), with a non-nil artifact map on success.
func TestMockPollIdempotent(t *testing.T) {
	m := NewMock()
	ctx := context.Background()
	req := Request{RunID: "run_idem", Stage: models.StagePlan, SeedTitle: "T", Attempt: 1}
	if err := m.Start(ctx, req); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	var first Outcome
	var firstOut map[string]any
	for i := 1; i <= 3; i++ {
		outcome, out, err := m.Poll(ctx, req.RunID)
		if err != nil {
			t.Fatalf("poll %d: %v", i, err)
		}
		if i == 1 {
			first, firstOut = outcome, out
			continue
		}
		if outcome != first {
			t.Errorf("poll %d: outcome = %d, want %d (idempotent)", i, outcome, first)
		}
		if !reflect.DeepEqual(out, firstOut) {
			t.Errorf("poll %d: artifact = %v, want %v (idempotent)", i, out, firstOut)
		}
	}
	if first != OutcomeSucceeded {
		t.Fatalf("outcome = %d, want OutcomeSucceeded", first)
	}
	if firstOut == nil {
		t.Fatal("artifact map = nil, want non-nil on success")
	}
}

// TestMockConcurrentStartPoll pins the "safe for concurrent use"
// requirement: 32 goroutines each Start+Poll a distinct runID (mix of
// stages), while 8 goroutines repeatedly Poll one shared started runID.
// Outcomes are not asserted here — the -race run is the real check — but
// the work must finish without deadlock or panic within the bound.
func TestMockConcurrentStartPoll(t *testing.T) {
	m := NewMock()
	ctx := context.Background()

	shared := Request{RunID: "run_shared", Stage: models.StageExecute, SeedTitle: "T", Attempt: 1}
	if err := m.Start(ctx, shared); err != nil {
		t.Fatalf("Start(shared) = %v, want nil", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := Request{
				RunID:     fmt.Sprintf("run_conc_%d", i),
				Stage:     models.Stages[i%len(models.Stages)],
				SeedTitle: "T",
				Attempt:   1,
			}
			_ = m.Start(ctx, req)
			_, _, _ = m.Poll(ctx, req.RunID)
		}(i)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 16; j++ {
				_, _, _ = m.Poll(ctx, shared.RunID)
			}
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		// The -race detector (not this test) is what catches data races.
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent Start/Poll did not finish within 30s (deadlock?)")
	}
}
