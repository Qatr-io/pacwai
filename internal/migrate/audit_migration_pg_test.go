package migrate

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Qatr-io/pacwai/internal/audit"
)

func migrationByVersion(t *testing.T, version int) Migration {
	t.Helper()
	migrations, err := load()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	for _, migration := range migrations {
		if migration.Version == version {
			return migration
		}
	}
	t.Fatalf("migration %04d is missing", version)
	return Migration{}
}

func TestAuditMigrationUpDownReUpPreservesGenesis(t *testing.T) {
	pool := newProviderMigrationTestSchemaBase(t)
	ctx := context.Background()

	// Start from the version immediately before 0014, then use the production
	// migration runner for the up migration under test.
	applyProviderMigrationsUpTo(t, pool, 13)
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() after 0013: %v", err)
	}

	first, err := audit.Append(ctx, pool, audit.Event{
		Action:       "resource.created",
		ResourceType: "resource",
		ResourceID:   "res-before-down",
		Payload:      json.RawMessage(`{"phase":"before-down"}`),
	})
	if err != nil {
		t.Fatalf("append after 0014 up migration: %v", err)
	}
	if first.PrevHash != audit.GenesisHash {
		t.Fatalf("first entry PrevHash = %q, want genesis %q", first.PrevHash, audit.GenesisHash)
	}

	migration := migrationByVersion(t, 14)
	if _, err := pool.Exec(ctx, migration.DownSQL); err != nil {
		t.Fatalf("apply 0014 down migration: %v", err)
	}
	var auditColumns int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name = 'entry_hash'
	`).Scan(&auditColumns); err != nil {
		t.Fatalf("check audit table after down migration: %v", err)
	}
	if auditColumns != 0 {
		t.Fatal("0014 down migration did not drop the audit trail")
	}

	// Remove only the ledger row for 0014 so Run() must apply the up SQL again.
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version=$1`, migration.Version); err != nil {
		t.Fatalf("clear 0014 ledger row: %v", err)
	}
	if err := Run(ctx, pool); err != nil {
		t.Fatalf("Run() re-applying 0014: %v", err)
	}

	second, err := audit.Append(ctx, pool, audit.Event{
		Action:       "resource.created",
		ResourceType: "resource",
		ResourceID:   "res-after-reup",
		Payload:      json.RawMessage(`{"phase":"after-reup"}`),
	})
	if err != nil {
		t.Fatalf("append after 0014 re-up migration: %v", err)
	}
	if second.PrevHash != audit.GenesisHash {
		t.Fatalf("first entry after re-up PrevHash = %q, want genesis %q", second.PrevHash, audit.GenesisHash)
	}
	if err := audit.Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after 0014 down/re-up: %v", err)
	}
}
