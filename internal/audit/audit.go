// Package audit implements the tamper-evident audit chain.
//
// Each entry links to its predecessor through prev_hash. entry_hash is the
// lowercase hex SHA-256 of prev_hash || 0x00 || canonical_json, where
// canonical_json is produced by one canonicalizer shared by append and
// verify: fixed-order struct fields, nullable actor/workspace as JSON null
// or string, and the payload canonicalized through encoding/json with
// json.Number so object keys are sorted and numeric literals survive
// unchanged. id, created_at and entry_hash itself are excluded from the
// preimage; created_at stays DB-generated.
//
// What the chain detects: modification of any hashed field, middle-row
// deletion and link breaks. What it does not detect: an attacker with DB
// write access can recompute an unkeyed chain after tampering, and deleting
// the head is invisible without an external anchor (a previously published
// head hash). Verification is a package function only in this slice.
//
// Appending is serialized by one transaction-scoped advisory lock that
// InTx acquires before invoking its callback, so a callback can perform
// business mutations and append audit entries in the same transaction
// without ever taking the lock after the fact. There is a single global
// chain: no sharding, no async writer.
package audit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// GenesisHash is the prev_hash of the first entry: the lowercase hex
	// SHA-256 of "pacwai-audit-genesis-v1".
	GenesisHash = "8f14fee1d3c5a8f8c633017decc45299b8aa63118687f2b7a27d79776134e992"

	// auditLockKey is the fixed advisory-lock key that serializes every
	// append across transactions and application replicas.
	auditLockKey = "pacwai-audit"

	// auditTable is the chain table created by migration 0014_audit.
	auditTable = "audit"
)

// Event is one audited operation. ActorUserID and WorkspaceID are pointers
// so an absent value stays distinguishable from an empty string in the
// canonical form.
type Event struct {
	ActorUserID  *string
	Action       string
	ResourceType string
	ResourceID   string
	WorkspaceID  *string
	Payload      json.RawMessage
}

// Entry is a stored audit row. The embedded Event carries the hashed
// fields; PrevHash and EntryHash carry the chain link. CreatedAt is
// DB-generated and not part of the hash.
type Entry struct {
	ID int64
	Event
	PrevHash  string
	EntryHash string
	CreatedAt time.Time
}

// Tx is a transaction that already holds the audit chain lock. It embeds
// pgx.Tx so a callback can perform business mutations in the same
// transaction and then call Append.
type Tx struct {
	pgx.Tx
}

// InTx begins a transaction, acquires the audit chain advisory lock, and
// only then invokes fn. Any error — from the lock, from fn, or from a Tx
// append — rolls back; the transaction commits only when fn returns nil.
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(*Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin audit transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// The context may already be cancelled when this runs; the
			// rollback must still reach the server to release the lock.
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, auditLockKey); err != nil {
		return fmt.Errorf("acquire audit chain lock: %w", err)
	}
	if err := fn(&Tx{tx}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit audit transaction: %w", err)
	}
	committed = true
	return nil
}

// Append inserts event as the new tail of the chain in its own locked
// transaction and returns the inserted entry.
func Append(ctx context.Context, pool *pgxpool.Pool, event Event) (Entry, error) {
	var entry Entry
	err := InTx(ctx, pool, func(tx *Tx) error {
		var err error
		entry, err = tx.Append(ctx, event)
		return err
	})
	if err != nil {
		return Entry{}, err
	}
	return entry, nil
}

// Append links event after the current chain head and inserts it using the
// same transaction that holds the lock. Callers must not acquire the lock
// themselves; use InTx.
func (tx *Tx) Append(ctx context.Context, event Event) (Entry, error) {
	return appendEntry(ctx, tx.Tx, event)
}

// Verify streams the whole chain in one statement snapshot (ORDER BY id)
// and re-checks the genesis link, every prev_hash link, and every entry
// hash with the same canonicalizer used on append. It does not cache an
// expected head across queries. An empty chain is valid. The first error
// identifies the offending row.
func Verify(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `
		SELECT id, actor_user_id, action, resource_type, resource_id, workspace_id,
		       payload, prev_hash, entry_hash, created_at
		FROM `+auditTable+` ORDER BY id`)
	if err != nil {
		return fmt.Errorf("verify audit query: %w", err)
	}
	defer rows.Close()

	prevHash := GenesisHash
	for rows.Next() {
		var entry Entry
		err := rows.Scan(&entry.ID, &entry.ActorUserID, &entry.Action, &entry.ResourceType,
			&entry.ResourceID, &entry.WorkspaceID, &entry.Payload, &entry.PrevHash,
			&entry.EntryHash, &entry.CreatedAt)
		if err != nil {
			return fmt.Errorf("scan audit entry: %w", err)
		}
		if err := verifyEntry(entry, prevHash); err != nil {
			return err
		}
		prevHash = entry.EntryHash
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate audit chain: %w", err)
	}
	return nil
}

func appendEntry(ctx context.Context, tx pgx.Tx, event Event) (Entry, error) {
	// Canonicalize before touching the chain so a malformed payload fails
	// without consuming a head read or a sequence value.
	payload, err := canonicalPayloadJSON(event.Payload)
	if err != nil {
		return Entry{}, err
	}

	prevHash := GenesisHash
	err = tx.QueryRow(ctx, `SELECT entry_hash FROM `+auditTable+` ORDER BY id DESC LIMIT 1`).Scan(&prevHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, fmt.Errorf("read audit chain head: %w", err)
	}

	hash, err := entryHash(prevHash, event)
	if err != nil {
		return Entry{}, err
	}

	entry := Entry{
		Event:     event,
		PrevHash:  prevHash,
		EntryHash: hash,
	}
	entry.Event.Payload = json.RawMessage(payload) // report what was stored, not the raw input
	err = tx.QueryRow(ctx, `
		INSERT INTO `+auditTable+` (actor_user_id, action, resource_type, resource_id, workspace_id, payload, prev_hash, entry_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		RETURNING id, created_at`,
		event.ActorUserID, event.Action, event.ResourceType, event.ResourceID,
		event.WorkspaceID, payload, prevHash, hash,
	).Scan(&entry.ID, &entry.CreatedAt)
	if err != nil {
		return Entry{}, fmt.Errorf("insert audit entry: %w", err)
	}
	return entry, nil
}

// verifyEntry checks one entry against the hash its predecessor must have.
// It is the per-row half shared by Verify (streamed) and verifyEntries
// (in-memory).
func verifyEntry(entry Entry, expectedPrevHash string) error {
	if entry.PrevHash != expectedPrevHash {
		return fmt.Errorf("audit entry %d: prev_hash mismatch (got %q, want %q)", entry.ID, entry.PrevHash, expectedPrevHash)
	}
	hash, err := entryHash(entry.PrevHash, entry.Event)
	if err != nil {
		return fmt.Errorf("audit entry %d: recompute entry_hash: %w", entry.ID, err)
	}
	if hash != entry.EntryHash {
		return fmt.Errorf("audit entry %d: entry_hash mismatch (got %q, want %q)", entry.ID, entry.EntryHash, hash)
	}
	return nil
}

// verifyEntries checks an in-memory chain: genesis, every link, every hash.
func verifyEntries(entries []Entry) error {
	prevHash := GenesisHash
	for _, entry := range entries {
		if err := verifyEntry(entry, prevHash); err != nil {
			return err
		}
		prevHash = entry.EntryHash
	}
	return nil
}

// canonicalEvent fixes the field order of the hashed JSON document. The
// order is part of the hash contract; do not reorder these fields.
type canonicalEvent struct {
	ActorUserID  *string         `json:"actor_user_id"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resource_type"`
	ResourceID   string          `json:"resource_id"`
	WorkspaceID  *string         `json:"workspace_id"`
	Payload      json.RawMessage `json:"payload"`
	PrevHash     string          `json:"prev_hash"`
}

// canonicalEntryJSON is the single canonicalizer for the hashed document.
// id, created_at and entry_hash are excluded from the preimage by design.
func canonicalEntryJSON(prevHash string, event Event) ([]byte, error) {
	payload, err := canonicalPayloadJSON(event.Payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(canonicalEvent{
		ActorUserID:  event.ActorUserID,
		Action:       event.Action,
		ResourceType: event.ResourceType,
		ResourceID:   event.ResourceID,
		WorkspaceID:  event.WorkspaceID,
		Payload:      payload,
		PrevHash:     prevHash,
	})
}

// canonicalPayloadJSON decodes the payload with json.Decoder.UseNumber and
// re-marshals it with encoding/json, so object keys are sorted recursively
// and numeric literals pass through byte-for-byte. An empty or nil payload
// means {}. Malformed JSON, trailing values, exponent-notation numbers and
// negative-zero numbers are rejected: PostgreSQL jsonb rewrites the latter
// two forms (1e2 to 100, -0.0 to 0.0), which would break hash stability.
func canonicalPayloadJSON(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return []byte("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("payload is not valid JSON: %w", err)
	}
	if dec.More() {
		return nil, errors.New("payload has trailing data after the JSON value")
	}
	if err := validatePayloadNumbers(value); err != nil {
		return nil, err
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("canonicalize payload: %w", err)
	}
	return out, nil
}

// validatePayloadNumbers walks the decoded object/array tree and rejects
// number literals PostgreSQL jsonb would rewrite. UseNumber guarantees every
// number arrives as json.Number, so the check is on literals, not on a raw
// byte regex; strings such as "1e2" are untouched.
func validatePayloadNumbers(value any) error {
	switch typed := value.(type) {
	case map[string]any:
		for _, item := range typed {
			if err := validatePayloadNumbers(item); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for _, item := range typed {
			if err := validatePayloadNumbers(item); err != nil {
				return err
			}
		}
		return nil
	case json.Number:
		literal := string(typed)
		if strings.ContainsAny(literal, "eE") {
			return fmt.Errorf("payload number %s uses exponent notation; PostgreSQL jsonb would rewrite it", literal)
		}
		if isNegativeZero(literal) {
			return fmt.Errorf("payload number %s is negative zero; PostgreSQL jsonb would rewrite it", literal)
		}
		return nil
	default:
		// string, bool and null carry no numeric form.
		return nil
	}
}

// isNegativeZero reports whether a decoded number literal is a negative
// zero ("-0", "-0.0", "-0.000", …). Ordinary decimals, trailing zeros,
// negative non-zero values and large integers are not.
func isNegativeZero(literal string) bool {
	if !strings.HasPrefix(literal, "-") {
		return false
	}
	return strings.TrimLeft(literal[1:], ".0") == ""
}

// entryHash is the lowercase hex SHA-256 of prev_hash || 0x00 ||
// canonical_json.
func entryHash(prevHash string, event Event) (string, error) {
	canonical, err := canonicalEntryJSON(prevHash, event)
	if err != nil {
		return "", err
	}
	preimage := make([]byte, 0, len(prevHash)+1+len(canonical))
	preimage = append(preimage, prevHash...)
	preimage = append(preimage, 0)
	preimage = append(preimage, canonical...)
	sum := sha256.Sum256(preimage)
	return hex.EncodeToString(sum[:]), nil
}
