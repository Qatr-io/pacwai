package domain

import (
	"fmt"

	"github.com/Qatr-io/pacwai/internal/secretscan"
)

// scanRunArtifact applies the S5-c2 secret scan to a stage artifact.
//
// Contract:
//   - no "diff" key, or a nil/empty diff value → nil (no-op): ideate/plan
//     artifacts and the mock runner never carry a diff. A nil artifact map
//     is safe here — indexing a nil map yields the zero value.
//   - "diff" present but not a string → plain error (fail-closed contract
//     violation). Deliberately NOT a *secretscan.ScanError: the type
//     identifies a scan REJECTION (findings on a reported diff); a
//     malformed artifact is a different failure, and conflating them
//     would misreport the stage's contract violation as a secret leak.
//   - findings → *secretscan.ScanError: the redacted message is what the
//     run_event error payload and the seed's blocked_reason carry. The
//     engine's output invariant (every terminal resolution except the
//     scan-validated success nulls run.output) neutralizes the pod's
//     pre-verdict report — ReportRunArtifact writes run.output under the
//     status='running' guard, BEFORE any verdict exists, so a
//     scanned-secret artifact must not persist.
//
// Pure function: no DB, no pool.
func scanRunArtifact(out map[string]any) error {
	raw, ok := out["diff"]
	if !ok || raw == nil {
		return nil
	}
	diff, ok := raw.(string)
	if !ok {
		return fmt.Errorf("artifact diff must be a string, got %T", raw)
	}
	if fs := secretscan.Findings(diff); len(fs) > 0 {
		return &secretscan.ScanError{Findings: fs}
	}
	return nil
}
