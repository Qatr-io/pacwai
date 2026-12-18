package secretscan

// S5-c2 contract tests for the server-side secret scan
// (internal/secretscan/secretscan.go).
//
// What is pinned is the observable contract from /tmp/opencode/s5c2-spec.md,
// never the implementation:
//
//   - Findings scans ADDED lines only: a '+' prefix, excluding '+++' file
//     headers. Context (' ') and removed ('-') lines are never scanned, since
//     a secret already committed in the repo was not introduced by this run
//     and would block the stage on every subsequent attempt.
//   - Each rule of the MVP table is reported by its pattern ID, with a 1-based
//     line number inside the whole diff string.
//   - One finding per offending line: the first match wins.
//   - ScanError.Error() names the patterns and the lines and NEVER carries the
//     matched text. That is the security property: the engine copies
//     rerr.Error() verbatim into the run_event error payload, so a leak here
//     is a credential leak in the timeline.
//
// Every credential below is a documented vendor example or an obviously fake
// value; none is real.
//
// These tests are the RED of the slice: written against the spec before
// secretscan.go exists.

import (
	"strings"
	"testing"
)

// ScanError must satisfy error: the engine's failure path does
// errors.As(rerr, &se) with se a *secretscan.ScanError to decide whether the
// run's persisted output has to be nulled out.
var _ error = (*ScanError)(nil)

// findingShape pins the exported struct shape at compile time. A Finding
// carries a rule ID and a line — never the matched text.
var _ = Finding{Pattern: "aws_access_key", Line: 1}

// diffOf joins lines into a unified-diff string: each element is exactly one
// line, so an expected Line is the plain 1-based index of that element.
func diffOf(lines ...string) string {
	return strings.Join(lines, "\n")
}

// hasFinding reports whether got holds the given (pattern, line) pair.
func hasFinding(got []Finding, pattern string, line int) bool {
	for _, f := range got {
		if f.Pattern == pattern && f.Line == line {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Findings — positive cases
// ---------------------------------------------------------------------------

// TestFindingsPatterns pins one positive case per pattern ID of the MVP table
// (aws_access_key covers both the AKIA and ASIA prefixes, github_pat both the
// classic ghp_ and the fine-grained github_pat_ forms). Each secret sits in a
// realistic unified diff — ---/+++ headers, an @@ hunk header and context
// lines — so the expected Line is a non-trivial 1-based index into the whole
// string. Exactly one finding is expected per diff: every fixture is chosen so
// no other rule fires on any of its lines.
func TestFindingsPatterns(t *testing.T) {
	cases := []struct {
		name    string
		diff    string
		pattern string
		line    int
	}{
		{
			name: "aws access key (AKIA)",
			diff: diffOf(
				"--- a/deploy/config.yaml",          // 1
				"+++ b/deploy/config.yaml",          // 2
				"@@ -1,3 +1,4 @@",                   // 3
				" env: production",                  // 4  context
				`+aws_key = "AKIAIOSFODNN7EXAMPLE"`, // 5  added
				" region: us-east-1",                // 6  context
			),
			pattern: "aws_access_key",
			line:    5,
		},
		{
			name: "aws session key (ASIA)",
			diff: diffOf(
				"--- a/deploy/config.yaml",                  // 1
				"+++ b/deploy/config.yaml",                  // 2
				"@@ -1,2 +1,3 @@",                           // 3
				`+aws_session_key = "ASIAQEXAMPLEKEY12345"`, // 4  added
				" replicas: 2",                              // 5  context
			),
			pattern: "aws_access_key",
			line:    4,
		},
		{
			name: "aws key deeper in the diff",
			diff: diffOf(
				"--- a/deploy/kustomization.yaml",  // 1
				"+++ b/deploy/kustomization.yaml",  // 2
				"@@ -1,3 +1,6 @@",                  // 3
				" namespace: pacwai",               // 4  context
				" resources:",                      // 5  context
				"+  # rotated staging credentials", // 6  added, no secret
				"+aws_key: AKIAIOSFODNN7EXAMPLE",   // 7  added
				" replicas: 2",                     // 8  context
			),
			pattern: "aws_access_key",
			line:    7,
		},
		{
			name: "github classic PAT (ghp_)",
			diff: diffOf(
				"--- a/.env",  // 1
				"+++ b/.env",  // 2
				"@@ -1 +1 @@", // 3
				`+ghp_pat = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"`, // 4  added
			),
			pattern: "github_pat",
			line:    4,
		},
		{
			name: "github fine-grained PAT (github_pat_)",
			diff: diffOf(
				"--- a/.env",  // 1
				"+++ b/.env",  // 2
				"@@ -1 +1 @@", // 3
				`+fine_grained_pat = "github_pat_11ABCDEF0123456789_abcdefghij"`, // 4 added
			),
			pattern: "github_pat",
			line:    4,
		},
		{
			name: "private key PEM block",
			diff: diffOf(
				"--- a/certs/app.pem",                          // 1
				"+++ b/certs/app.pem",                          // 2
				"@@ -1,2 +1,3 @@",                              // 3
				`+key_pem = "-----BEGIN RSA PRIVATE KEY-----"`, // 4  added
				" version: v1",                                 // 5  context
			),
			pattern: "private_key_pem",
			line:    4,
		},
		{
			name: "JWT",
			diff: diffOf(
				"--- a/config/session.yaml", // 1
				"+++ b/config/session.yaml", // 2
				"@@ -1,2 +1,3 @@",           // 3
				`+session = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def"`, // 4 added
				" ttl: 3600", // 5  context
			),
			pattern: "jwt",
			line:    4,
		},
		{
			name: "generic assignment",
			diff: diffOf(
				"--- a/config/app.yaml",     // 1
				"+++ b/config/app.yaml",     // 2
				"@@ -1,2 +1,3 @@",           // 3
				`+api_key = "abc123XYZ456"`, // 4  added
				" debug: false",             // 5  context
			),
			pattern: "generic_assignment",
			line:    4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Findings(tc.diff)
			if len(got) != 1 {
				t.Fatalf("Findings() = %v (len %d), want exactly 1 finding", got, len(got))
			}
			if got[0].Pattern != tc.pattern {
				t.Errorf("Findings()[0].Pattern = %q, want %q", got[0].Pattern, tc.pattern)
			}
			if got[0].Line != tc.line {
				t.Errorf("Findings()[0].Line = %d, want %d", got[0].Line, tc.line)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Findings — scan scope and non-secrets
// ---------------------------------------------------------------------------

// TestFindingsScanScope pins the "added lines only" rule and the near-misses.
// Every fixture carries a value that WOULD satisfy generic_assignment if the
// line were scanned (a keyword, then a >=12-char non-placeholder value), so a
// scanner that ignores the '+' / '-' / '+++' / '@@' prefixes reports a finding
// and fails here.
//
// The '+++' and '@@' rows are deliberately contrived — real file and hunk
// headers do not contain credentials — because an innocuous header would not
// distinguish "header skipped" from "header happens to be harmless".
func TestFindingsScanScope(t *testing.T) {
	cases := []struct {
		name string
		diff string
	}{
		{
			name: "secret on a context line",
			diff: diffOf(
				"--- a/config/app.yaml",
				"+++ b/config/app.yaml",
				"@@ -1 +1 @@",
				" token=abcdefgh12345678", // context: leading space
			),
		},
		{
			name: "secret on a removed line",
			diff: diffOf(
				"--- a/config/app.yaml",
				"+++ b/config/app.yaml",
				"@@ -1 +1 @@",
				"-token=abcdefgh12345678", // removed
			),
		},
		{
			name: "secret in a +++ file header",
			diff: diffOf("+++ b/config/token=abcdefgh12345678.conf"),
		},
		{
			name: "secret in an @@ hunk header",
			diff: diffOf("@@ -1 +1 @@ token=abcdefgh12345678"),
		},
		{
			name: "value shorter than the 12-char minimum",
			diff: diffOf("+token=abc123"),
		},
		{
			name: "public key block is not a private key",
			diff: diffOf(
				"--- a/certs/app.pem",
				"+++ b/certs/app.pem",
				"@@ -1 +1 @@",
				`+key_pem = "-----BEGIN PUBLIC KEY-----"`,
			),
		},
		{
			name: "prose with no pattern",
			diff: diffOf(
				"--- a/README.md",
				"+++ b/README.md",
				"@@ -1 +1 @@",
				"+This change renames the deploy script and updates the README.",
			),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Findings(tc.diff); len(got) != 0 {
				t.Errorf("Findings() = %v, want no findings", got)
			}
		})
	}
}

// TestFindingsPlaceholders pins the placeholder exclusion of
// generic_assignment: an obviously placeholder value is not a secret. Each
// value is long enough to clear the 12-char minimum and free of any other
// rule's keyword, so a scanner without the exclusion reports a finding.
//
// The exclusion is specified case-insensitively; "XXXXXXXXXXXXXXXX" is the
// isolating case for that. The last two rows are negative either way (asterisks
// and angle brackets are outside the value character class), and are kept to
// document that they must stay silent.
func TestFindingsPlaceholders(t *testing.T) {
	lines := []string{
		"+token=your_token_here",
		"+api_key: XXXX",
		"+api_key: XXXXXXXXXXXXXXXX", // upper-case: pins the case-insensitive exclusion
		"+secret=placeholder",
		"+secret=placeholder_value",
		"+password=changeme1234567",
		"+token=example_value_1234",
		"+token=test_value_1234567",
		"+token=dummy_value_123456",
		"+token=none_of_your_biz",
		"+token=null_value_1234567",
		"+token=true_not_real_1234",
		"+token=false_not_real_1234",
		"+password=<REDACTED>",
		"+password=<REDACTED-BY-TOOL>",
		"+password=**************",
		"+token=redacted_value_123",
	}
	for _, line := range lines {
		t.Run(line, func(t *testing.T) {
			if got := Findings(diffOf(line)); len(got) != 0 {
				t.Errorf("Findings(%q) = %v, want no findings (placeholder value)", line, got)
			}
		})
	}
}

// TestFindingsEmpty pins the zero-finding returns. Only the length is pinned:
// whether Findings hands back nil or an empty slice is not part of the
// contract.
func TestFindingsEmpty(t *testing.T) {
	cases := []struct {
		name string
		diff string
	}{
		{"empty string", ""},
		{
			name: "no added lines",
			diff: diffOf(
				"--- a/config/app.yaml",
				"+++ b/config/app.yaml",
				"@@ -1,3 +1,3 @@",
				" unchanged: 1",
				"-removed: 1",
			),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Findings(tc.diff); len(got) != 0 {
				t.Errorf("Findings() = %v, want no findings", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Findings — aggregation
// ---------------------------------------------------------------------------

// TestFindingsMultipleLines pins that each offending added line contributes
// its own finding, with the line number of that line and not of the first.
func TestFindingsMultipleLines(t *testing.T) {
	diff := diffOf(
		"--- a/deploy/config.yaml",          // 1
		"+++ b/deploy/config.yaml",          // 2
		"@@ -1,3 +1,5 @@",                   // 3
		`+aws_key = "AKIAIOSFODNN7EXAMPLE"`, // 4  added
		" replicas: 2",                      // 5  context
		`+jwt_session = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def"`, // 6 added
	)
	got := Findings(diff)
	if len(got) != 2 {
		t.Fatalf("Findings() = %v (len %d), want 2 findings", got, len(got))
	}
	if !hasFinding(got, "aws_access_key", 4) {
		t.Errorf("Findings() = %v, want an aws_access_key finding at line 4", got)
	}
	if !hasFinding(got, "jwt", 6) {
		t.Errorf("Findings() = %v, want a jwt finding at line 6", got)
	}
}

// TestFindingsFirstMatchPerLine pins that a line matching several rules yields
// exactly one finding.
func TestFindingsFirstMatchPerLine(t *testing.T) {
	t.Run("aws key and JWT on one line", func(t *testing.T) {
		// Both aws_access_key and jwt match. aws_access_key is first both in
		// the spec's ordered table and in the line itself, so the winner is
		// unambiguous under either reading of "first match".
		got := Findings(diffOf(
			`+aws = "AKIAIOSFODNN7EXAMPLE" eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def`,
		))
		if len(got) != 1 {
			t.Fatalf("Findings() = %v (len %d), want exactly 1 finding", got, len(got))
		}
		if got[0].Pattern != "aws_access_key" {
			t.Errorf("Findings()[0].Pattern = %q, want %q", got[0].Pattern, "aws_access_key")
		}
		if got[0].Line != 1 {
			t.Errorf("Findings()[0].Line = %d, want 1", got[0].Line)
		}
	})
	t.Run("one finding however many rules match", func(t *testing.T) {
		// generic_assignment (the "token" keyword) and jwt both match. The spec
		// orders the table (jwt ahead of generic_assignment) but does not say
		// whether "first match per line" means first in table order or leftmost
		// in the line, so only the count and the line are pinned here.
		got := Findings(diffOf(
			`+token = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def"`,
		))
		if len(got) != 1 {
			t.Fatalf("Findings() = %v (len %d), want exactly 1 finding", got, len(got))
		}
		if got[0].Line != 1 {
			t.Errorf("Findings()[0].Line = %d, want 1", got[0].Line)
		}
	})
}

// ---------------------------------------------------------------------------
// ScanError — redaction and truncation
// ---------------------------------------------------------------------------

// TestScanErrorRedaction is the hard security pin: a ScanError built from real
// findings must name every pattern and its line, and must not contain any of
// the credential text — not whole, not in part. The engine copies
// ScanError.Error() straight into the run_event error payload, so anything
// matched ends up in the timeline.
func TestScanErrorRedaction(t *testing.T) {
	secrets := []string{
		"AKIAIOSFODNN7EXAMPLE",
		"ghp_16C7e42F292c6912E7710c838347Ae178B4a",
		"-----BEGIN RSA PRIVATE KEY-----",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def",
		"abc123XYZ456",
	}
	diff := diffOf(
		"--- a/deploy/values.yaml",                                    // 1
		"+++ b/deploy/values.yaml",                                    // 2
		"@@ -1 +1 @@",                                                 // 3
		`+aws_key = "AKIAIOSFODNN7EXAMPLE"`,                           // 4 added
		`+ghp_pat = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"`,       // 5 added
		`+key_pem = "-----BEGIN RSA PRIVATE KEY-----"`,                // 6 added
		`+session = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def"`, // 7 added
		`+api_key = "abc123XYZ456"`,                                   // 8 added
	)
	got := Findings(diff)
	if len(got) != len(secrets) {
		t.Fatalf("Findings() returned %d findings, want %d", len(got), len(secrets))
	}
	msg := (&ScanError{Findings: got}).Error()

	for _, want := range []string{"secret scan failed", "aws_access_key", "@L"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Error() = %q, want it to contain %q", msg, want)
		}
	}
	for _, secret := range secrets {
		if strings.Contains(msg, secret) {
			t.Errorf("Error() leaks a secret: %q contains %q", msg, secret)
		}
	}
	// A partial or truncated leak is still a leak.
	for _, fragment := range []string{"AKIA", "ghp_", "PRIVATE KEY", "eyJhbGci", "XYZ456"} {
		if strings.Contains(msg, fragment) {
			t.Errorf("Error() leaks the secret fragment %q (message %q)", fragment, msg)
		}
	}
}

// TestScanErrorTruncation pins the message shape when a run reports more
// findings than the message shows: the TOTAL count, then the first five
// pattern@line pairs, then "+M more" — and nothing past the fifth.
//
// The five listed are the five lowest line numbers: the spec's example
// ("p1@L1, p2@L2 (+M more)") and its expected event text ("aws_access_key@L<N>")
// both read as document order, and a message whose order varied run to run
// would be nondeterministic.
func TestScanErrorTruncation(t *testing.T) {
	diff := diffOf(
		"--- a/deploy/values.yaml",                                    // 1
		"+++ b/deploy/values.yaml",                                    // 2
		"@@ -1,2 +1,9 @@",                                             // 3
		`+api_key = "abc123XYZ456"`,                                   // 4  generic_assignment
		" region: us-east-1",                                          // 5  context
		`+aws_key = "AKIAIOSFODNN7EXAMPLE"`,                           // 6  aws_access_key
		`+ghp_pat = "ghp_16C7e42F292c6912E7710c838347Ae178B4a"`,       // 7  github_pat
		`+key_pem = "-----BEGIN RSA PRIVATE KEY-----"`,                // 8  private_key_pem
		`+session = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.abc123def"`, // 9  jwt
		`+client_secret = "supersecretvalue123"`,                      // 10 generic_assignment
		`+aws_backup = "ASIAQEXAMPLEKEY12345"`,                        // 11 aws_access_key
	)
	got := Findings(diff)
	if len(got) != 7 {
		t.Fatalf("Findings() returned %d findings, want 7", len(got))
	}
	msg := (&ScanError{Findings: got}).Error()

	if !strings.Contains(msg, "7 finding(s)") {
		t.Errorf("Error() = %q, want it to report the total count %q", msg, "7 finding(s)")
	}
	for _, pair := range []string{
		"generic_assignment@L4",
		"aws_access_key@L6",
		"github_pat@L7",
		"private_key_pem@L8",
		"jwt@L9",
	} {
		if !strings.Contains(msg, pair) {
			t.Errorf("Error() = %q, want it to list %q", msg, pair)
		}
	}
	if !strings.Contains(msg, "+2 more") {
		t.Errorf("Error() = %q, want a %q suffix", msg, "+2 more")
	}
	for _, pair := range []string{"generic_assignment@L10", "aws_access_key@L11"} {
		if strings.Contains(msg, pair) {
			t.Errorf("Error() = %q, want %q past the fifth finding", msg, pair)
		}
	}
}

// ---------------------------------------------------------------------------
// ScanText — the event-payload entry point (S8 review M-1)
// ---------------------------------------------------------------------------

// TestScanText pins the contract difference from Findings: ScanText scans
// EVERY line (no '+' filter) — a bare secret line is a finding here, while
// Findings would skip it as non-diff content. Placeholder exclusion and
// one-finding-per-line still apply (same matchLine core).
func TestScanText(t *testing.T) {
	// A bare AKIA line (no '+' prefix): Findings skips it, ScanText must
	// catch it — this is the log-dump leak the S8 read surface introduced.
	bare := "aws_key = AKIAIOSFODNN7EXAMPLE"
	if len(Findings(bare)) != 0 {
		t.Errorf("Findings(%q) = %v, want no finding (no '+' prefix)", bare, Findings(bare))
	}
	got := ScanText(bare)
	if len(got) != 1 || !hasFinding(got, "aws_access_key", 1) {
		t.Errorf("ScanText(%q) = %v, want one aws_access_key@L1", bare, got)
	}

	// Multi-line: ascending line numbers within the whole text.
	text := "starting run\nreplica = 1\n-----BEGIN RSA PRIVATE KEY-----\n"
	got = ScanText(text)
	if len(got) != 1 || !hasFinding(got, "private_key_pem", 3) {
		t.Errorf("ScanText multi-line = %v, want one private_key_pem@L3", got)
	}

	// Placeholder values stay excluded (match-then-filter inherited).
	if n := len(ScanText("api_key = XXXXXXXXXXXXXXXX")); n != 0 {
		t.Errorf("ScanText placeholder = %d findings, want 0", n)
	}

	// Clean text: no findings (nil-or-empty is not the contract).
	if n := len(ScanText("stub agent started stage execute")); n != 0 {
		t.Errorf("ScanText clean = %d findings, want 0", n)
	}

	// One finding per line even when two rules match (table order wins):
	// both aws_access_key (the AKIA token) and generic_assignment (the
	// "api_key = " assignment) match this line — aws_access_key is first
	// in the table and wins.
	got = ScanText("api_key = AKIAIOSFODNN7EXAMPLE")
	if len(got) != 1 || !hasFinding(got, "aws_access_key", 1) {
		t.Errorf("ScanText double-match = %v, want exactly one aws_access_key finding", got)
	}
}
