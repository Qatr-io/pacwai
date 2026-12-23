package migrate

import (
	"os"
	"testing"
	"time"
)

// TestMigrationLockWaitBudgetTable pins the M3-0 parsing contract for
// PACWAI_MIGRATION_LOCK_TIMEOUT. It deliberately does not require PostgreSQL:
// budget parsing is pure startup configuration and must be validated before any
// database work begins.
func TestMigrationLockWaitBudgetTable(t *testing.T) {
	tests := []struct {
		name    string
		setEnv  bool
		value   string
		want    time.Duration
		wantErr bool
	}{
		{
			name:   "unset uses default",
			setEnv: false,
			want:   240 * time.Second,
		},
		{
			name:   "empty uses default",
			setEnv: true,
			value:  "",
			want:   240 * time.Second,
		},
		{
			name:   "whitespace padded duration is trimmed",
			setEnv: true,
			value:  "  30s  ",
			want:   30 * time.Second,
		},
		{
			name:    "malformed duration is rejected",
			setEnv:  true,
			value:   "not-a-duration",
			wantErr: true,
		},
		{
			name:    "zero duration is rejected",
			setEnv:  true,
			value:   "0s",
			wantErr: true,
		},
		{
			name:    "negative duration is rejected",
			setEnv:  true,
			value:   "-1s",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv(migrationLockEnvVar, tt.value)
			} else {
				// t.Setenv both records the original value for cleanup and makes
				// the test safe against accidental t.Parallel use. Removing the
				// variable after that call still restores the caller's environment.
				t.Setenv(migrationLockEnvVar, "")
				if err := os.Unsetenv(migrationLockEnvVar); err != nil {
					t.Fatalf("unset %s: %v", migrationLockEnvVar, err)
				}
			}

			got, err := migrationLockWaitBudget()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("migrationLockWaitBudget() = %v, nil; want a configuration error", got)
				}
				if got != 0 {
					t.Errorf("migrationLockWaitBudget() returned %v with error %v; want duration 0 on invalid configuration", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("migrationLockWaitBudget() returned unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("migrationLockWaitBudget() = %v, want %v", got, tt.want)
			}
		})
	}
}
