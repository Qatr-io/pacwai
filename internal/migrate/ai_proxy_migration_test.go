package migrate

import (
	"strings"
	"testing"
)

func TestAIMigrationAddsReservationContract(t *testing.T) {
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	var migration *Migration
	for i := range migrations {
		if migrations[i].Version == 18 {
			migration = &migrations[i]
		}
	}
	if migration == nil {
		t.Fatal("migration 0018_ai_proxy is not loaded")
	}
	if migration.Name != "ai_proxy" {
		t.Errorf("migration name = %q, want ai_proxy", migration.Name)
	}

	columns := []string{
		"ai_start_id", "ai_token_hash", "ai_provider_id", "ai_provider_type",
		"ai_provider_scope", "ai_upstream_base_url", "ai_start_expires_at",
	}
	for _, column := range columns {
		if !strings.Contains(migration.UpSQL, "ADD COLUMN "+column) {
			t.Errorf("up migration does not add %s", column)
		}
		if !strings.Contains(migration.DownSQL, "DROP COLUMN IF EXISTS "+column) {
			t.Errorf("down migration does not drop %s", column)
		}
	}
	if !strings.Contains(migration.UpSQL, "CREATE UNIQUE INDEX agent_session_ai_token_hash_unique") ||
		!strings.Contains(migration.UpSQL, "WHERE ai_token_hash IS NOT NULL") {
		t.Error("up migration lacks the partial unique token-hash index")
	}
	checkStart := strings.Index(migration.UpSQL, "agent_session_ai_reservation_check")
	if checkStart < 0 {
		t.Fatal("up migration lacks the reservation CHECK")
	}
	check := migration.UpSQL[checkStart:]
	if !strings.Contains(check, "num_nonnulls") || !strings.Contains(check, "IN (0, 6)") {
		t.Error("reservation CHECK is not an exact all-or-none six-column contract")
	}
	if strings.Contains(check, "ai_start_expires_at") {
		t.Error("reservation expiration must be excluded from the all-or-none CHECK")
	}
}
