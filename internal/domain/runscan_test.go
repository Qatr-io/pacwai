package domain

// S5-c2 contract tests for the engine's secret-scan hook
// (internal/domain/runscan.go).
//
// scanRunArtifact is the seam applyRunResult calls before it opens a
// transaction. A stage artifact whose "diff" carries a credential must fail the
// run through the existing rerr path, and the failure must be typed
// *secretscan.ScanError: the type identifies a scan REJECTION (findings on a
// reported diff) as opposed to any other artifact contract violation — the
// redacted message is what the run_event and blocked_reason carry. (The
// engine's output invariant — every non-success terminal resolution nulls
// run.output — covers the pod reporting its artifact BEFORE the verdict;
// ReportRunArtifact writes run.output while the run is still 'running'.)
//
// The hook is a pure function — no DB, no pool — so these are free-function
// tests.
//
// Every credential below is a documented vendor example or an obviously fake
// value; none is real.
//
// These tests are the RED of the slice: written against the spec before
// runscan.go exists.

import (
	"errors"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/secretscan"
)

// cleanDiff is a realistic artifact diff with no credential. The mock runner
// emits no "diff" at all, so this stands in for a stage that produced one.
const cleanDiff = `--- a/internal/config/config.go
+++ b/internal/config/config.go
@@ -1,3 +1,4 @@
 package config

+const DefaultTimeout = 30 * time.Second
`

// awsSecretDiff carries the documented AWS example access key on an added line.
const awsSecretDiff = `--- a/deploy/config.yaml
+++ b/deploy/config.yaml
@@ -1,2 +1,3 @@
+aws_key = "AKIAIOSFODNN7EXAMPLE"
 region: us-east-1
`

// genericSecretDiff carries a long, non-placeholder value behind an assignment.
const genericSecretDiff = `--- a/config/app.yaml
+++ b/config/app.yaml
@@ -1 +1 @@
+token=abcdefgh12345678
`

// TestScanRunArtifactNoOp pins the no-op cases: nothing to scan means the
// artifact passes untouched. This is what keeps the mock-runner smoke green —
// the mock emits no "diff", and ideate/plan artifacts never carry one.
func TestScanRunArtifactNoOp(t *testing.T) {
	cases := []struct {
		name string
		out  map[string]any
	}{
		{"nil artifact", nil},
		{"no diff key", map[string]any{"summary": "wired the timeout"}},
		{"nil diff value", map[string]any{"diff": nil}},
		{"empty diff", map[string]any{"diff": ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := scanRunArtifact(tc.out); err != nil {
				t.Errorf("scanRunArtifact(%s) = %v, want nil", tc.name, err)
			}
		})
	}
}

// TestScanRunArtifactCleanDiff pins that a diff with no credential passes,
// alongside the other artifact fields.
func TestScanRunArtifactCleanDiff(t *testing.T) {
	out := map[string]any{"summary": "rotated the timeout", "diff": cleanDiff}
	if err := scanRunArtifact(out); err != nil {
		t.Errorf("scanRunArtifact(clean diff) = %v, want nil", err)
	}
}

// TestScanRunArtifactSecret pins the finding path end to end through the
// domain: the error must be a *secretscan.ScanError (so the engine's errors.As
// fires and nulls run.output), must carry the findings, and must not leak the
// credential — its message is copied verbatim into the run_event error payload.
func TestScanRunArtifactSecret(t *testing.T) {
	const secret = "AKIAIOSFODNN7EXAMPLE"
	err := scanRunArtifact(map[string]any{"summary": "rotated", "diff": awsSecretDiff})
	if err == nil {
		t.Fatal("scanRunArtifact(diff with a secret) = nil, want an error")
	}
	var se *secretscan.ScanError
	if !errors.As(err, &se) {
		t.Fatalf("scanRunArtifact error is %T (%v), want *secretscan.ScanError", err, err)
	}
	if len(se.Findings) < 1 {
		t.Error("ScanError.Findings is empty, want at least 1 finding")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error message leaks the secret %q: %q", secret, err.Error())
	}
}

// TestScanRunArtifactGenericSecret pins the generic_assignment rule through the
// same domain path: a long value behind a keyword is a finding.
func TestScanRunArtifactGenericSecret(t *testing.T) {
	err := scanRunArtifact(map[string]any{"summary": "rotated", "diff": genericSecretDiff})
	if err == nil {
		t.Fatal("scanRunArtifact(diff with a secret) = nil, want an error")
	}
	var se *secretscan.ScanError
	if !errors.As(err, &se) {
		t.Fatalf("scanRunArtifact error is %T (%v), want *secretscan.ScanError", err, err)
	}
	if len(se.Findings) < 1 {
		t.Error("ScanError.Findings is empty, want at least 1 finding")
	}
}

// TestScanRunArtifactNonStringDiff pins the fail-closed contract violation:
// "diff" present but not a string is an error — and NOT a *secretscan.ScanError.
// The engine nulls run.output only for a real finding, so wrapping a schema
// violation in a ScanError would misreport it.
func TestScanRunArtifactNonStringDiff(t *testing.T) {
	cases := []struct {
		name string
		diff any
	}{
		{"int", 42},
		{"bool", true},
		{"map", map[string]any{"text": "token=abcdefgh12345678"}},
		{"slice", []string{"token=abcdefgh12345678"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := scanRunArtifact(map[string]any{"diff": tc.diff})
			if err == nil {
				t.Fatalf(`scanRunArtifact({"diff": %v}) = nil, want an error (fail closed)`, tc.diff)
			}
			var se *secretscan.ScanError
			if errors.As(err, &se) {
				t.Errorf("scanRunArtifact error is %T (%v), want a plain error, not *secretscan.ScanError", err, err)
			}
		})
	}
}
