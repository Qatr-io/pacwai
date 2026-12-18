package domain

import (
	"errors"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// TestSeedTransitions covers the seed state machine: the M1-visible subset
// (every (current, target) pair over staged/queued/stopped/closed against
// the expected transitions) plus a full pin of the S4 map.
func TestSeedTransitions(t *testing.T) {
	m1 := []string{models.SeedStaged, models.SeedQueued, models.SeedStopped, models.SeedClosed}
	want := map[string]map[string]bool{
		models.SeedStaged:  {models.SeedQueued: true, models.SeedClosed: true},
		models.SeedQueued:  {models.SeedStopped: true},
		models.SeedStopped: {models.SeedClosed: true},
		models.SeedClosed:  {},
	}
	for _, cur := range m1 {
		for _, target := range m1 {
			if cur == target {
				continue
			}
			got := false
			for _, from := range seedTransitions[target] {
				if from == cur {
					got = true
				}
			}
			if want[cur][target] != got {
				t.Errorf("transition %s -> %s = %v, want %v", cur, target, got, want[cur][target])
			}
		}
	}
	// S4 pins the full machine. The engine (orchestrator) drives the
	// running/awaiting_approval/blocked/failed/merged transitions with
	// direct SQL inside its own transactions; this map guards the
	// API-facing edges (stage / stop / close). RetrySeed does its own
	// status check.
	wantMap := map[string][]string{
		models.SeedQueued:           {models.SeedStaged},
		models.SeedRunning:          {models.SeedQueued, models.SeedBlocked},
		models.SeedAwaitingApproval: {models.SeedRunning},
		models.SeedBlocked:          {models.SeedRunning},
		models.SeedFailed:           {models.SeedRunning, models.SeedAwaitingApproval},
		models.SeedMerged:           {models.SeedRunning, models.SeedAwaitingApproval},
		models.SeedStopped:          {models.SeedQueued, models.SeedRunning, models.SeedAwaitingApproval, models.SeedBlocked, models.SeedFailed},
		models.SeedClosed:           {models.SeedStaged, models.SeedStopped, models.SeedRunning, models.SeedAwaitingApproval, models.SeedBlocked, models.SeedFailed},
	}
	if len(seedTransitions) != len(wantMap) {
		t.Errorf("seedTransitions has %d targets, want %d", len(seedTransitions), len(wantMap))
	}
	for target, wantSources := range wantMap {
		gotSources := seedTransitions[target]
		if len(gotSources) != len(wantSources) {
			t.Errorf("transitions to %s: got %v, want %v", target, gotSources, wantSources)
			continue
		}
		for _, from := range wantSources {
			found := false
			for _, got := range gotSources {
				if got == from {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("transitions to %s missing source %s (got %v)", target, from, gotSources)
			}
		}
	}
}

func TestSeedPolicyResolveError(t *testing.T) {
	// Explicitly requested def that cannot be used → 404 (the caller named
	// a specific thing that does not exist).
	if !org.IsNotFound(seedPolicyResolveError(true)) {
		t.Error("explicit missing def must map to 404")
	}
	// Failed fallback (workspace pointer / is_default) → 409 no_policy.
	var e *org.Error
	if !errors.As(seedPolicyResolveError(false), &e) || e.Kind != org.ErrNoContext {
		t.Error("failed fallback must map to 409 no_context")
	}
}

func TestPolicyDefVisible(t *testing.T) {
	ws1, ws2 := "wsp_1", "wsp_2"
	cases := []struct {
		name  string
		defWS *string
		wsID  string
		want  bool
	}{
		{"ws def in own ws", &ws1, ws1, true},
		{"ws def in other ws", &ws2, ws1, false},
		{"instance def (null ws) visible", nil, ws1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &models.PolicyDefinition{ID: "pld_x", WorkspaceID: c.defWS}
			if got := policyDefVisible(d, c.wsID); got != c.want {
				t.Fatalf("policyDefVisible() = %v, want %v", got, c.want)
			}
		})
	}
}
