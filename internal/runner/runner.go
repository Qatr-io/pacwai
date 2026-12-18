// Package runner executes one stage run of a seed. S5-a made the seam
// asynchronous (Start/Poll): the engine starts a run and polls it each
// tick until a terminal outcome, so a runner may take minutes per run
// without freezing the serial scheduler. The mock runner is in-process,
// deterministic (the dev/CI/smoke mode) and resolves in the same tick as
// its Start; the S5-c K8s runner (three phases: prepare → agent →
// finalize) plugs in behind PACWAI_RUNNER_MODE.
package runner

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/Qatr-io/pacwai/internal/models"
)

// Request is one stage execution handed to the runner.
type Request struct {
	RunID         string
	SeedID        string
	ProjectID     string
	Stage         string
	Attempt       int
	SeedTitle     string
	SeedBodyMD    string
	Specification *string
	// Note carries the changes_requested decision note of the previous
	// attempt (the stage is re-run with the reviewer's feedback).
	Note *string
	// Deadline is the run's deadline as stamped by the engine; the S5-c
	// K8s runner mints its GSA token with TTL = Deadline.Sub(now) + 5m
	// margin (design §6: the token must outlive the run, no longer).
	Deadline time.Time
}

// Outcome is the state of a started run.
type Outcome int

const (
	OutcomeRunning   Outcome = iota // not finished yet — engine waits and re-polls
	OutcomeSucceeded                // finished with artifact
	OutcomeFailed                   // finished with error
)

// Runner executes stage runs asynchronously (see Start and Poll).
type Runner interface {
	// Start accepts one stage execution (the run row already exists in
	// the DB, status 'running'). Non-nil error = the attempt could not
	// start. Implementations must be safe for concurrent use.
	Start(ctx context.Context, req Request) error
	// Poll reports the state of a started run. Idempotent: the engine
	// calls it every tick until a terminal outcome.
	Poll(ctx context.Context, runID string) (Outcome, map[string]any, error)
}

// Mock is the in-process runner: every stage "completes" immediately with
// a deterministic, schema-valid artifact. It is the CI/smoke/dev mode
// (the default without a cluster). State is kept in a mutex-guarded map
// so Start/Poll are safe for concurrent use; Polling an unknown runID is
// an error (state lost after a restart — the engine treats it as
// transient and the deadline sweep is the safety net).
//
// Test hook: a seed body containing "[mock-fail:<stage>:<n>]" makes the
// mock fail the first n attempts of that stage (e.g.
// "[mock-fail:execute:3]" fails attempts 1–3 of execute). The failure is
// delivered by Poll (OutcomeFailed + an error), never by Start, which
// accepts every request. This lets the smoke exercise the blocked path
// and the maintainer retry.
type Mock struct {
	mu  sync.Mutex
	out map[string]mockResult
}

type mockResult struct {
	outcome Outcome
	art     map[string]any
	err     error
}

// NewMock builds the mock runner.
func NewMock() *Mock { return &Mock{out: map[string]mockResult{}} }

var failMarkerRE = regexp.MustCompile(`\[mock-fail:([a-z]+):([0-9]+)\]`)

// failAttempts reports how many attempts of stage the body marker fails.
func failAttempts(body, stage string) int {
	for _, m := range failMarkerRE.FindAllStringSubmatch(body, -1) {
		if m[1] == stage {
			n, err := strconv.Atoi(m[2])
			if err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// Start implements Runner: computes the deterministic outcome and stores
// it under the runID (re-Starting the same runID overwrites — the engine
// retries a stage with a fresh run row, but a reused id is last-write-
// wins). It returns nil for any accepted request, even when the stored
// outcome will be a failure: the failure is delivered by Poll.
func (m *Mock) Start(_ context.Context, req Request) error {
	outcome, art, err := mockRun(req)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.out[req.RunID] = mockResult{outcome: outcome, art: art, err: err}
	return nil
}

// Poll implements Runner: idempotent state report of a started run. An
// unknown runID (never started, or state lost after a restart) returns an
// error with OutcomeRunning — the engine re-polls and the deadline sweep
// is the safety net.
func (m *Mock) Poll(_ context.Context, runID string) (Outcome, map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res, ok := m.out[runID]
	if !ok {
		return OutcomeRunning, nil, fmt.Errorf("mock runner: unknown run %q (never started or state lost after restart)", runID)
	}
	return res.outcome, res.art, res.err
}

// mockRun applies the deterministic S4 outcome logic: the fail-marker
// hook fails the attempt, otherwise every stage produces its schema-valid
// artifact.
func mockRun(req Request) (Outcome, map[string]any, error) {
	if n := failAttempts(req.SeedBodyMD, req.Stage); n > 0 && req.Attempt <= n {
		return OutcomeFailed, nil, fmt.Errorf("mock runner: forced failure of stage %s (attempt %d of %d)", req.Stage, req.Attempt, n)
	}
	switch req.Stage {
	case models.StageIdeate:
		spec := "## Specification\n\n" + req.SeedTitle + "\n"
		if req.SeedBodyMD != "" {
			spec += "\n" + req.SeedBodyMD + "\n"
		}
		return OutcomeSucceeded, map[string]any{"specification_md": spec}, nil
	case models.StagePlan:
		return OutcomeSucceeded, map[string]any{"plan_md": "## Plan\n\nDeliver " + req.SeedTitle + " through the five stages."}, nil
	default:
		return OutcomeSucceeded, map[string]any{
			"summary": fmt.Sprintf("%s stage completed for %q (attempt %d)", req.Stage, req.SeedTitle, req.Attempt),
		}, nil
	}
}
