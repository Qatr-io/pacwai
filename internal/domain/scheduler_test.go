package domain

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

// TestRoutineRunStatusForSeed pins the S3 hook mapping: a seed's terminal
// status decides the outcome of its routine run; non-terminal statuses map
// to nothing.
func TestRoutineRunStatusForSeed(t *testing.T) {
	cases := []struct {
		seedStatus string
		want       string
		wantOK     bool
	}{
		{models.SeedStopped, models.RoutineStatusCancelled, true},
		{models.SeedClosed, models.RoutineStatusCancelled, true},
		{models.SeedMerged, models.RoutineStatusSucceeded, true},
		{models.SeedFailed, models.RoutineStatusFailed, true},
		{models.SeedBlocked, models.RoutineStatusFailed, true},
		{models.SeedStaged, "", false},
		{models.SeedQueued, "", false},
		{models.SeedRunning, "", false},
		{models.SeedAwaitingApproval, "", false},
	}
	for _, c := range cases {
		got, ok := routineRunStatusForSeed(c.seedStatus)
		if got != c.want || ok != c.wantOK {
			t.Errorf("routineRunStatusForSeed(%q) = (%q, %v), want (%q, %v)", c.seedStatus, got, ok, c.want, c.wantOK)
		}
	}
}
