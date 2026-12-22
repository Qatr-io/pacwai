package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The pure unit tests below exercise the hash and chain contracts without a
// database. The unexported seams are intentionally narrow: canonicalPayloadJSON
// is the canonicalizer required by the hash contract, entryHash applies the
// documented prev_hash || 0x00 || canonical_json preimage, and verifyEntries is
// the in-memory half of Verify's per-row checks.

func TestGenesisHashIsSHA256OfDomainString(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("pacwai-audit-genesis-v1"))
	got := hex.EncodeToString(sum[:])
	if GenesisHash != got {
		t.Fatalf("GenesisHash = %q, want %q", GenesisHash, got)
	}
}

func TestCanonicalEntryJSONUsesFixedFieldOrder(t *testing.T) {
	t.Parallel()
	prev := GenesisHash
	event := Event{
		ActorUserID:  stringPointer("user-1"),
		Action:       "resource.created",
		ResourceType: "resource",
		ResourceID:   "res-1",
		WorkspaceID:  stringPointer("ws-1"),
		Payload:      json.RawMessage(`{"b":2,"a":1}`),
	}
	got, err := canonicalEntryJSON(prev, event)
	if err != nil {
		t.Fatalf("canonicalEntryJSON: %v", err)
	}
	want := `{"actor_user_id":"user-1","action":"resource.created","resource_type":"resource","resource_id":"res-1","workspace_id":"ws-1","payload":{"a":1,"b":2},"prev_hash":"` + prev + `"}`
	if string(got) != want {
		t.Fatalf("canonicalEntryJSON() =\n%s\nwant\n%s", got, want)
	}
}

func TestCanonicalPayloadJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload json.RawMessage
		want    string
	}{
		{
			name:    "nil payload becomes empty object",
			payload: nil,
			want:    `{}`,
		},
		{
			name:    "empty payload becomes empty object",
			payload: json.RawMessage(``),
			want:    `{}`,
		},
		{
			name:    "object keys are sorted recursively",
			payload: json.RawMessage(`{"b":[2,{"d":4,"c":3}],"a":1}`),
			want:    `{"a":1,"b":[2,{"c":3,"d":4}]}`,
		},
		{
			name:    "duplicate object keys collapse to the last value",
			payload: json.RawMessage(`{"a":1,"a":2}`),
			want:    `{"a":2}`,
		},
		{
			name:    "non-ASCII and HTML characters are canonicalized",
			payload: json.RawMessage(`{"text":"héllo <>&"}`),
			want:    `{"text":"héllo \u003c\u003e\u0026"}`,
		},
		{
			name:    "JSON nulls are preserved",
			payload: json.RawMessage(`{"a":null,"b":[null]}`),
			want:    `{"a":null,"b":[null]}`,
		},
		{
			name:    "allowed decimals and large integers preserve their literals",
			payload: json.RawMessage(`{"a":-0.5,"b":-10,"c":-1.100,"d":0,"e":0.0,"f":0.00,"g":9007199254740993,"h":123456789012345678901234567890}`),
			want:    `{"a":-0.5,"b":-10,"c":-1.100,"d":0,"e":0.0,"f":0.00,"g":9007199254740993,"h":123456789012345678901234567890}`,
		},
		{
			name:    "exponent notation inside strings remains valid",
			payload: json.RawMessage(`{"value":"1e2"}`),
			want:    `{"value":"1e2"}`,
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := canonicalPayloadJSON(tt.payload)
			if err != nil {
				t.Fatalf("canonicalPayloadJSON(%s) error = %v, want nil", tt.payload, err)
			}
			if string(got) != tt.want {
				t.Fatalf("canonicalPayloadJSON(%s) = %s, want %s", tt.payload, got, tt.want)
			}
		})
	}
}

func TestCanonicalPayloadJSONRejectsUnsafeNumbersAndMalformedJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload json.RawMessage
	}{
		{name: "negative zero", payload: json.RawMessage(`-0`)},
		{name: "negative zero decimal", payload: json.RawMessage(`-0.0`)},
		{name: "negative zero with trailing zeros", payload: json.RawMessage(`-0.000`)},
		{name: "negative zero nested in object", payload: json.RawMessage(`{"a":-0.0}`)},
		{name: "negative zero nested in array", payload: json.RawMessage(`[{"a":[-0.000]}]`)},
		{name: "lowercase exponent", payload: json.RawMessage(`1e2`)},
		{name: "uppercase exponent", payload: json.RawMessage(`1E2`)},
		{name: "explicit plus exponent", payload: json.RawMessage(`1e+2`)},
		{name: "negative exponent", payload: json.RawMessage(`1e-7`)},
		{name: "exponent nested in decoded tree", payload: json.RawMessage(`{"a":[1,{"b":2e3}]}`)},
		{name: "malformed object", payload: json.RawMessage(`{`)},
		{name: "malformed array", payload: json.RawMessage(`[1,`)},
		{name: "trailing object", payload: json.RawMessage(`{} {}`)},
		{name: "trailing null", payload: json.RawMessage(`{} null`)},
		{name: "leading whitespace before trailing value", payload: json.RawMessage(` {"a":1} {"b":2}`)},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := canonicalPayloadJSON(tt.payload)
			if err == nil {
				t.Fatalf("canonicalPayloadJSON(%s) = %s, want error", tt.payload, got)
			}
		})
	}
}

func TestEntryHashKnownVectors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		event Event
		want  string
	}{
		{
			name: "basic event with sorted payload",
			event: Event{
				ActorUserID:  stringPointer("user-1"),
				Action:       "resource.created",
				ResourceType: "resource",
				ResourceID:   "res-1",
				WorkspaceID:  stringPointer("ws-1"),
				Payload:      json.RawMessage(`{"b":2,"a":1}`),
			},
			want: "ac09ffc7289bea24808e745bd26d5679b9b05fc9a27c94418b07696d37397a00",
		},
		{
			name: "nullable fields and empty payload",
			event: Event{
				Action:       "system.start",
				ResourceType: "system",
				ResourceID:   "global",
				Payload:      json.RawMessage(``),
			},
			want: "c717c69885e473c097d2eb50f0c6f85bb984d6a1e596ac5ed0d41109f1888a95",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := entryHash(GenesisHash, tt.event)
			if err != nil {
				t.Fatalf("entryHash() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("entryHash() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVerifyEntries(t *testing.T) {
	t.Parallel()
	events := []Event{
		{Action: "resource.created", ResourceType: "resource", ResourceID: "res-1", Payload: json.RawMessage(`{"n":1}`)},
		{Action: "resource.updated", ResourceType: "resource", ResourceID: "res-1", Payload: json.RawMessage(`{"n":2}`)},
		{Action: "resource.deleted", ResourceType: "resource", ResourceID: "res-1", Payload: json.RawMessage(`{}`)},
	}
	valid := buildTestChain(t, events...)

	t.Run("empty chain is valid", func(t *testing.T) {
		t.Parallel()
		if err := verifyEntries(nil); err != nil {
			t.Fatalf("verifyEntries(empty) = %v, want nil", err)
		}
	})

	t.Run("valid contiguous chain", func(t *testing.T) {
		t.Parallel()
		if err := verifyEntries(valid); err != nil {
			t.Fatalf("verifyEntries(valid) = %v, want nil", err)
		}
	})

	tamperTests := []struct {
		name   string
		mutate func([]Entry)
	}{
		{
			name: "tampered action",
			mutate: func(entries []Entry) {
				entries[1].Action = "resource.tampered"
			},
		},
		{
			name: "tampered payload",
			mutate: func(entries []Entry) {
				entries[1].Payload = json.RawMessage(`{"n":999}`)
			},
		},
		{
			name: "tampered prev hash",
			mutate: func(entries []Entry) {
				entries[1].PrevHash = strings.Repeat("0", 64)
			},
		},
		{
			name: "tampered entry hash",
			mutate: func(entries []Entry) {
				entries[1].EntryHash = strings.Repeat("1", 64)
			},
		},
	}
	for _, tt := range tamperTests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entries := cloneTestChain(valid)
			tt.mutate(entries)
			err := verifyEntries(entries)
			if err == nil {
				t.Fatal("verifyEntries(tampered) = nil, want error")
			}
			if !strings.Contains(err.Error(), "2") {
				t.Fatalf("verifyEntries(tampered) error = %v, want it to identify row 2", err)
			}
		})
	}

	t.Run("middle deletion is detected", func(t *testing.T) {
		t.Parallel()
		entries := cloneTestChain(valid)
		deleted := append(entries[:1], entries[2:]...)
		err := verifyEntries(deleted)
		if err == nil {
			t.Fatal("verifyEntries(deleted middle row) = nil, want error")
		}
	})

	t.Run("reordering is detected", func(t *testing.T) {
		t.Parallel()
		entries := cloneTestChain(valid)
		entries[0], entries[1] = entries[1], entries[0]
		err := verifyEntries(entries)
		if err == nil {
			t.Fatal("verifyEntries(reordered) = nil, want error")
		}
	})

	t.Run("genesis mismatch is detected", func(t *testing.T) {
		t.Parallel()
		entries := cloneTestChain(valid)
		entries[0].PrevHash = strings.Repeat("f", 64)
		err := verifyEntries(entries)
		if err == nil {
			t.Fatal("verifyEntries(wrong genesis) = nil, want error")
		}
	})
}

func buildTestChain(t *testing.T, events ...Event) []Entry {
	t.Helper()
	entries := make([]Entry, 0, len(events))
	prev := GenesisHash
	for i, event := range events {
		hash, err := entryHash(prev, event)
		if err != nil {
			t.Fatalf("entryHash() for event %d: %v", i, err)
		}
		entries = append(entries, Entry{
			ID:        int64(i + 1),
			Event:     event,
			PrevHash:  prev,
			EntryHash: hash,
			CreatedAt: time.Unix(int64(1700000000+i), 0).UTC(),
		})
		prev = hash
	}
	return entries
}

func cloneTestChain(entries []Entry) []Entry {
	out := make([]Entry, len(entries))
	copy(out, entries)
	return out
}

func stringPointer(value string) *string { return &value }
