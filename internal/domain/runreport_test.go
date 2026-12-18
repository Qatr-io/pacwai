package domain

// S8 review M-1 contract tests for the event-payload secret scan
// (scanEventPayload in runreport.go). The timeline read surface serves
// pod-reported payloads to project viewers; the scan rejects secret-
// carrying entries at the write path, with the redacted message the
// handler turns into a 422.
//
// Every credential below is a documented vendor example or an obviously
// fake value; none is real.

import (
	"errors"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/org"
)

// TestScanEventPayloadClean pins the no-op: the shapes real pods report
// (stub agent messages, numbers, booleans, nested context) pass.
func TestScanEventPayloadClean(t *testing.T) {
	clean := []map[string]any{
		nil,
		{},
		{"message": "stub agent started stage execute"},
		{"message": "token refresh ok", "attempt": 2, "ok": true},
		{"context": map[string]any{"stage": "merge", "detail": "none=null=true"}},
		{"lines": []any{"plain log line", "replica: 1"}},
		{"message": "api_key = XXXXXXXXXXXXXXXX"}, // placeholder value
	}
	for i, p := range clean {
		if err := scanEventPayload(p); err != nil {
			t.Errorf("clean payload #%d %v: %v, want nil", i, p, err)
		}
	}
}

// TestScanEventPayloadFindings pins the rejection: a secret anywhere in
// the payload (value at any depth, object key included) yields an
// org invalid error (422 via writeErr) whose message names the pattern
// and NEVER carries the secret text — the same redaction property the
// artifact scan has, because the message reaches the HTTP response.
func TestScanEventPayloadFindings(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		pattern string
	}{
		{
			name:    "secret in message value",
			payload: map[string]any{"message": "aws_key = AKIAIOSFODNN7EXAMPLE"},
			pattern: "aws_access_key",
		},
		{
			name:    "secret nested in map",
			payload: map[string]any{"context": map[string]any{"token": "ghp_abcdefghijklmnopqrstuvwxyz0123456789"}},
			pattern: "github_pat",
		},
		{
			name:    "secret inside array element",
			payload: map[string]any{"lines": []any{"ok", "-----BEGIN RSA PRIVATE KEY-----"}},
			pattern: "private_key_pem",
		},
		{
			name:    "secret as object key",
			payload: map[string]any{"AKIAIOSFODNN7EXAMPLE": "value"},
			pattern: "aws_access_key",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := scanEventPayload(tc.payload)
			if err == nil {
				t.Fatalf("payload %v: nil error, want rejection", tc.payload)
			}
			var dErr *org.Error
			if !errors.As(err, &dErr) || dErr.HTTPStatus() != 422 {
				t.Errorf("error %v (%T) is not an org invalid error (422)", err, err)
			}
			if !strings.Contains(err.Error(), tc.pattern) {
				t.Errorf("error %q does not name the pattern %q", err.Error(), tc.pattern)
			}
			// The redaction property: no fragment of the credential in
			// the message (it is rendered to the pod's HTTP response).
			for _, frag := range []string{"AKIA", "ghp_", "BEGIN RSA"} {
				if strings.Contains(err.Error(), frag) {
					t.Errorf("error %q leaks the secret fragment %q", err.Error(), frag)
				}
			}
		})
	}
}

// TestScanEventPayloadNonStringIgnored pins the type filter: numbers,
// booleans and nulls are never scanned (no string to leak); only strings
// at any depth are.
func TestScanEventPayloadNonStringIgnored(t *testing.T) {
	p := map[string]any{"count": 42, "ratio": 1.5, "ok": false, "nothing": nil}
	if err := scanEventPayload(p); err != nil {
		t.Errorf("non-string payload: %v, want nil", err)
	}
}
