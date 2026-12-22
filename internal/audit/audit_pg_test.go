// Postgres-backed tests for the M3 Slice A audit foundation.
//
// These tests are opt-in and use the repository's isolated-schema pattern:
// PACWAI_TEST_DB_URL must point to a disposable database, every test receives
// a uniquely named schema, and all audit objects are created and dropped there.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Qatr-io/pacwai/internal/migrate"
)

func newAuditPGPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("PACWAI_TEST_DB_URL")
	if dsn == "" {
		t.Skip("PACWAI_TEST_DB_URL not set; skipping Postgres-backed audit tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	schema := fmt.Sprintf("audittest_%d_%d", os.Getpid(), time.Now().UnixNano())
	schemaSQL := pgx.Identifier{schema}.Sanitize()
	searchPath := schemaSQL + ", public"

	boot, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to PACWAI_TEST_DB_URL: %v", err)
	}
	if _, err := boot.Exec(ctx, "CREATE SCHEMA "+schemaSQL); err != nil {
		boot.Close(ctx)
		t.Fatalf("create test schema %s: %v", schema, err)
	}
	if err := boot.Close(ctx); err != nil {
		t.Fatalf("close bootstrap connection: %v", err)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse PACWAI_TEST_DB_URL: %v", err)
	}
	cfg.MaxConns = maxConns
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+searchPath)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open test pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		conn, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Errorf("reconnect to drop test schema %s: %v", schema, err)
			return
		}
		defer conn.Close(context.Background())
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schemaSQL+" CASCADE"); err != nil {
			t.Errorf("drop test schema %s: %v", schema, err)
		}
	})

	if err := migrate.Run(ctx, pool); err != nil {
		t.Fatalf("run migrations in test schema %s: %v", schema, err)
	}
	return pool
}

func TestAuditPGSequentialAppendAndVerify(t *testing.T) {
	pool := newAuditPGPool(t, 2)
	ctx := context.Background()

	first, err := Append(ctx, pool, Event{
		ActorUserID:  stringPointer("user-1"),
		Action:       "resource.created",
		ResourceType: "resource",
		ResourceID:   "res-1",
		WorkspaceID:  stringPointer("ws-1"),
		Payload:      json.RawMessage(`{"n":1}`),
	})
	if err != nil {
		t.Fatalf("first Append: %v", err)
	}
	if first.PrevHash != GenesisHash {
		t.Fatalf("first PrevHash = %q, want genesis %q", first.PrevHash, GenesisHash)
	}

	second, err := Append(ctx, pool, Event{
		Action:       "resource.updated",
		ResourceType: "resource",
		ResourceID:   "res-1",
		Payload:      json.RawMessage(`{"n":2}`),
	})
	if err != nil {
		t.Fatalf("second Append: %v", err)
	}
	if second.PrevHash != first.EntryHash {
		t.Fatalf("second PrevHash = %q, want first entry hash %q", second.PrevHash, first.EntryHash)
	}
	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after sequential appends: %v", err)
	}
}

func TestAuditPGInTxAppendsAndRollsBack(t *testing.T) {
	pool := newAuditPGPool(t, 2)
	ctx := context.Background()
	table := auditTable

	var before int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&before); err != nil {
		t.Fatalf("count audit rows before InTx: %v", err)
	}
	boom := errors.New("callback failure")
	err := InTx(ctx, pool, func(tx *Tx) error {
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTx(callback error) = %v, want %v", err, boom)
	}
	var after int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&after); err != nil {
		t.Fatalf("count audit rows after rollback: %v", err)
	}
	if after != before {
		t.Fatalf("failed InTx changed row count from %d to %d", before, after)
	}

	if err := InTx(ctx, pool, func(tx *Tx) error {
		_, err := tx.Append(ctx, Event{
			Action:       "resource.created",
			ResourceType: "resource",
			ResourceID:   "res-in-tx",
			Payload:      json.RawMessage(`{"source":"in-tx"}`),
		})
		return err
	}); err != nil {
		t.Fatalf("InTx(Tx.Append) = %v", err)
	}
	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after InTx append: %v", err)
	}
}

func TestAuditPGJSONBRoundTripPreservesHash(t *testing.T) {
	pool := newAuditPGPool(t, 2)
	ctx := context.Background()
	table := auditTable

	payload := json.RawMessage(`{
		"nested":{"flag":true,"items":[1,"two",null]},
		"text":"héllo <>&",
		"nulls":{"a":null,"b":[null]},
		"numbers":{"decimal":1.100,"tenth":0.1,"large_integer":9007199254740993,"big":123456789012345678901234567890}
	}`)
	appended, err := Append(ctx, pool, Event{
		ActorUserID:  stringPointer("user-1"),
		Action:       "resource.created",
		ResourceType: "resource",
		ResourceID:   "res-jsonb",
		WorkspaceID:  stringPointer("ws-1"),
		Payload:      payload,
	})
	if err != nil {
		t.Fatalf("Append JSONB round-trip event: %v", err)
	}

	var (
		actor           *string
		action          string
		resourceTyp     string
		resourceID      string
		workspace       *string
		storedRaw       []byte
		prevHash        string
		storedEntryHash string
		createdAt       time.Time
	)
	query := `SELECT actor_user_id,action,resource_type,resource_id,workspace_id,payload,prev_hash,entry_hash,created_at
	          FROM ` + pgx.Identifier{table}.Sanitize() + ` WHERE id=$1`
	err = pool.QueryRow(ctx, query, appended.ID).Scan(
		&actor, &action, &resourceTyp, &resourceID, &workspace, &storedRaw, &prevHash, &storedEntryHash, &createdAt,
	)
	if err != nil {
		t.Fatalf("read appended audit row: %v", err)
	}

	storedCanonical, err := canonicalPayloadJSON(json.RawMessage(storedRaw))
	if err != nil {
		t.Fatalf("canonicalize stored JSONB payload: %v", err)
	}
	appendedCanonical, err := canonicalPayloadJSON(payload)
	if err != nil {
		t.Fatalf("canonicalize supplied payload: %v", err)
	}
	if string(storedCanonical) != string(appendedCanonical) {
		t.Fatalf("stored JSONB canonical payload = %s, want %s", storedCanonical, appendedCanonical)
	}

	storedEvent := Event{
		ActorUserID:  actor,
		Action:       action,
		ResourceType: resourceTyp,
		ResourceID:   resourceID,
		WorkspaceID:  workspace,
		Payload:      json.RawMessage(storedRaw),
	}
	recomputed, err := entryHash(prevHash, storedEvent)
	if err != nil {
		t.Fatalf("entryHash after JSONB round trip: %v", err)
	}
	if recomputed != storedEntryHash {
		t.Fatalf("entry hash after JSONB round trip = %q, want %q", recomputed, storedEntryHash)
	}
	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after JSONB round trip: %v", err)
	}
}

func TestAuditPGAppendRejectsUnsafeNumbers(t *testing.T) {
	pool := newAuditPGPool(t, 2)
	ctx := context.Background()
	table := auditTable

	tests := []string{
		`-0`,
		`-0.0`,
		`-0.000`,
		`{"a":[1,{"b":2e3}]}`,
		`1e2`,
		`1E2`,
		`1e+2`,
		`1e-7`,
	}
	for i, payload := range tests {
		var before int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&before); err != nil {
			t.Fatalf("count before rejected append %d: %v", i, err)
		}
		_, err := Append(ctx, pool, Event{
			Action:       "resource.created",
			ResourceType: "resource",
			ResourceID:   fmt.Sprintf("res-unsafe-%d", i),
			Payload:      json.RawMessage(payload),
		})
		if err == nil {
			t.Fatalf("Append(%s) succeeded, want rejection", payload)
		}
		var after int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&after); err != nil {
			t.Fatalf("count after rejected append %d: %v", i, err)
		}
		if after != before {
			t.Fatalf("rejected Append(%s) changed row count from %d to %d", payload, before, after)
		}
	}
	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after rejected appends: %v", err)
	}
}

func TestAuditPGConcurrentAppendsProduceContiguousChain(t *testing.T) {
	const workers = 24
	pool := newAuditPGPool(t, workers)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	errs := make(chan error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(i int) {
			defer wg.Done()
			_, err := Append(ctx, pool, Event{
				Action:       "resource.created",
				ResourceType: "resource",
				ResourceID:   fmt.Sprintf("res-concurrent-%02d", i),
				Payload:      json.RawMessage(fmt.Sprintf(`{"worker":%d}`, i)),
			})
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Append: %v", err)
		}
	}

	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after concurrent appends: %v", err)
	}

	table := auditTable
	rows, err := pool.Query(ctx, `
		SELECT id,prev_hash,entry_hash
		FROM `+pgx.Identifier{table}.Sanitize()+`
		ORDER BY id`)
	if err != nil {
		t.Fatalf("query concurrent chain: %v", err)
	}
	defer rows.Close()

	prev := GenesisHash
	for i := 1; rows.Next(); i++ {
		var id int64
		var rowPrev, rowHash string
		if err := rows.Scan(&id, &rowPrev, &rowHash); err != nil {
			t.Fatalf("scan concurrent chain row: %v", err)
		}
		if id != int64(i) {
			t.Fatalf("concurrent chain has non-contiguous id at position %d: got %d", i, id)
		}
		if rowPrev != prev {
			t.Fatalf("concurrent chain link %d: prev_hash = %q, want %q", i, rowPrev, prev)
		}
		prev = rowHash
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate concurrent chain: %v", err)
	}
	if prev == GenesisHash {
		t.Fatal("concurrent appends inserted no rows")
	}
}

func TestAuditPGVerifyDetectsTamperingAndMiddleDeletion(t *testing.T) {
	pool := newAuditPGPool(t, 2)
	ctx := context.Background()
	table := auditTable
	quotedTable := pgx.Identifier{table}.Sanitize()

	if _, err := Append(ctx, pool, Event{Action: "a", ResourceType: "r", ResourceID: "1", Payload: json.RawMessage(`{"v":1}`)}); err != nil {
		t.Fatalf("append first: %v", err)
	}
	second, err := Append(ctx, pool, Event{Action: "b", ResourceType: "r", ResourceID: "2", Payload: json.RawMessage(`{"v":2}`)})
	if err != nil {
		t.Fatalf("append second: %v", err)
	}
	if _, err := Append(ctx, pool, Event{Action: "c", ResourceType: "r", ResourceID: "3", Payload: json.RawMessage(`{"v":3}`)}); err != nil {
		t.Fatalf("append third: %v", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE `+quotedTable+` SET action='tampered' WHERE id=$1`, second.ID); err != nil {
		t.Fatalf("tamper middle row: %v", err)
	}
	err = Verify(ctx, pool)
	if err == nil {
		t.Fatal("Verify after action tampering = nil, want error")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", second.ID)) {
		t.Fatalf("Verify tamper error = %v, want it to identify row %d", err, second.ID)
	}

	if _, err := pool.Exec(ctx, `UPDATE `+quotedTable+` SET action='b' WHERE id=$1`, second.ID); err != nil {
		t.Fatalf("restore middle row: %v", err)
	}
	if err := Verify(ctx, pool); err != nil {
		t.Fatalf("Verify after restoring tampered row: %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM `+quotedTable+` WHERE id=$1`, second.ID); err != nil {
		t.Fatalf("delete middle row: %v", err)
	}
	if err := Verify(ctx, pool); err == nil {
		t.Fatal("Verify after middle-row deletion = nil, want error")
	}
}
