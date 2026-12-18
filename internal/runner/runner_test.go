package runner

import (
	"context"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestMockArtifacts(t *testing.T) {
	m := NewMock()
	cases := []struct {
		stage string
		key   string
	}{
		{models.StageIdeate, "specification_md"},
		{models.StagePlan, "plan_md"},
		{models.StageExecute, "summary"},
		{models.StageReview, "summary"},
		{models.StageMerge, "summary"},
	}
	for _, c := range cases {
		out, err := m.Run(context.Background(), Request{Stage: c.stage, SeedTitle: "T", Attempt: 1})
		if err != nil {
			t.Fatalf("%s: %v", c.stage, err)
		}
		s, ok := out[c.key].(string)
		if !ok || s == "" {
			t.Errorf("%s: artifact key %q missing or empty: %v", c.stage, c.key, out)
		}
	}
}

func TestMockFailMarker(t *testing.T) {
	m := NewMock()
	req := Request{Stage: models.StageExecute, SeedTitle: "T", SeedBodyMD: "prefix [mock-fail:execute:2] suffix"}
	for attempt := 1; attempt <= 2; attempt++ {
		req.Attempt = attempt
		if _, err := m.Run(context.Background(), req); err == nil {
			t.Errorf("attempt %d: want forced failure", attempt)
		}
	}
	req.Attempt = 3
	if _, err := m.Run(context.Background(), req); err != nil {
		t.Errorf("attempt 3: want success, got %v", err)
	}
	// The marker is stage-scoped: another stage is unaffected.
	req.Stage = models.StageReview
	req.Attempt = 1
	if _, err := m.Run(context.Background(), req); err != nil {
		t.Errorf("review stage: want success, got %v", err)
	}
	// Zero/negative counts never fail.
	if n := failAttempts("[mock-fail:execute:0]", "execute"); n != 0 {
		t.Errorf("zero marker: got %d", n)
	}
}
