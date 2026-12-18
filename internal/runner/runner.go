// Package runner executes one stage run of a seed. S4 ships the mock
// runner — in-process, synchronous, deterministic artifacts (the dev/CI/
// smoke mode) — and defines the seam the S5 K8s runner (three phases:
// prepare → agent → finalize) plugs into behind PACWAI_RUNNER_MODE.
package runner

import (
	"context"
	"fmt"
	"regexp"
	"strconv"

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
}

// Runner executes stage runs. The engine calls Run synchronously inside
// its tick and validates the returned artifact against the stage schema;
// implementations must be safe for concurrent use. A non-nil error (or a
// nil artifact) fails the attempt.
type Runner interface {
	Run(ctx context.Context, req Request) (map[string]any, error)
}

// Mock is the in-process runner: every stage "completes" immediately with
// a deterministic, schema-valid artifact. It is the CI/smoke/dev mode
// (plan S5 keeps a mock mode as the default without a cluster).
//
// Test hook: a seed body containing "[mock-fail:<stage>:<n>]" makes the
// mock fail the first n attempts of that stage (e.g.
// "[mock-fail:execute:3]" fails attempts 1–3 of execute). This lets the
// smoke exercise the blocked path and the maintainer retry.
type Mock struct{}

// NewMock builds the mock runner.
func NewMock() *Mock { return &Mock{} }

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

// Run implements Runner: synchronous deterministic artifacts, with the
// [mock-fail:<stage>:<n>] body hook for testing failure paths.
func (m *Mock) Run(_ context.Context, req Request) (map[string]any, error) {
	if n := failAttempts(req.SeedBodyMD, req.Stage); n > 0 && req.Attempt <= n {
		return nil, fmt.Errorf("mock runner: forced failure of stage %s (attempt %d of %d)", req.Stage, req.Attempt, n)
	}
	switch req.Stage {
	case models.StageIdeate:
		spec := "## Specification\n\n" + req.SeedTitle + "\n"
		if req.SeedBodyMD != "" {
			spec += "\n" + req.SeedBodyMD + "\n"
		}
		return map[string]any{"specification_md": spec}, nil
	case models.StagePlan:
		return map[string]any{"plan_md": "## Plan\n\nDeliver " + req.SeedTitle + " through the five stages."}, nil
	default:
		return map[string]any{
			"summary": fmt.Sprintf("%s stage completed for %q (attempt %d)", req.Stage, req.SeedTitle, req.Attempt),
		}, nil
	}
}
