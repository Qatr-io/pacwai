// Server-side finalize scan (design §6 secret phase, S5-c2): the reported
// unified diff's ADDED lines are checked for secret patterns before the
// stage artifact is accepted. Fail-closed — one or more findings fail the
// run through the engine's existing rerr path — with mandatory redaction:
// a Finding carries the pattern ID and the line number, NEVER the matched
// text, because the engine copies ScanError.Error() verbatim into the
// run_event error payload (a leak there is a credential leak in the
// timeline).
//
// Scan scope is added lines only ('+' prefix, excluding '+++' file
// headers): a secret already present in the repo (a context ' ' line or a
// removed '-' line) was not introduced by this run, and flagging it would
// block the stage on every subsequent attempt.
//
// The heuristics are deliberately coarse (MVP table; no entropy scoring,
// no FQDN checks, no scan of "summary" prose): a false positive fails the
// run and a human retries (safe direction); a false negative is covered by
// the S7 push-protection second line (provider-side pre-commit scan).
package secretscan

import (
	"fmt"
	"regexp"
	"strings"
)

// Finding is one detected secret: a pattern-table rule name and the 1-based
// line of the offending added line. It never carries the matched text —
// that is the redaction property the ScanError message inherits.
type Finding struct {
	Pattern string // rule name: "aws_access_key" | "github_pat" | "private_key_pem" | "jwt" | "generic_assignment"
	Line    int    // 1-based line number within the diff string
}

// ScanError aggregates the findings of a single scan. Its message is the
// redacted, truncated finding list — the engine copies it verbatim into the
// run_event error payload — so it must never contain matched secret text,
// not even a fragment.
type ScanError struct {
	Findings []Finding
}

// maxListedFindings bounds how many pattern@line pairs Error() spells out
// before switching to the "(+N more)" suffix.
const maxListedFindings = 5

// Error renders "secret scan failed: N finding(s): " followed by the first
// maxListedFindings findings as "pattern@L" joined by ", ", plus
// " (+M more)" when N exceeds that. Findings are reported in the order
// held; Findings returns them in ascending line order, which is what makes
// the truncation deterministic. The matched text never appears, only the
// rule name and the line number.
func (e *ScanError) Error() string {
	if len(e.Findings) == 0 {
		return "secret scan failed: 0 finding(s)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "secret scan failed: %d finding(s): ", len(e.Findings))
	listed := e.Findings[:min(len(e.Findings), maxListedFindings)]
	for i, f := range listed {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s@L%d", f.Pattern, f.Line)
	}
	if more := len(e.Findings) - len(listed); more > 0 {
		fmt.Fprintf(&b, " (+%d more)", more)
	}
	return b.String()
}

// patternRule is one entry of the MVP pattern table.
type patternRule struct {
	name string
	re   *regexp.Regexp
	// filterPlaceholders marks a rule whose match must be post-filtered:
	// the captured value (submatch 1) is tested against
	// placeholderValueRe and a placeholder value is not a finding. RE2 has
	// no lookahead, so the exclusion cannot live in the rule's regexp.
	filterPlaceholders bool
}

// patternRules is the MVP secret table in match-priority order: the first
// rule that matches an added line wins, yielding at most one finding per
// line. Tie-break choice: table order, not leftmost-match-in-line — the
// simpler and deterministic reading (the pinned contract accepts either).
//
// Rule regexps follow the S5-c2 spec:
//   - aws_access_key:      \b(AKIA|ASIA)[0-9A-Z]{16}\b
//   - github_pat:          \bghp_[A-Za-z0-9]{36}\b | \bgithub_pat_[A-Za-z0-9_]{20,}\b
//     (combined into one regexp; ghp_ stays EXACTLY 36 — the trailing \b
//     rejects longer runs — and both alternatives start with a word
//     character, so one leading \b covers both)
//   - private_key_pem:     -----BEGIN [A-Z0-9 ]*PRIVATE KEY-----
//     (PRIVATE only: a public key block is not a secret)
//   - jwt:                 \beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b
//   - generic_assignment:  (?i) keyword [=|:] optional-quote value>=12 chars,
//     minus placeholder values (see filterPlaceholders)
var patternRules = []patternRule{
	{
		name: "aws_access_key",
		re:   regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`),
	},
	{
		name: "github_pat",
		re:   regexp.MustCompile(`\b(?:ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{20,})\b`),
	},
	{
		name: "private_key_pem",
		re:   regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	},
	{
		name: "jwt",
		re:   regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`),
	},
	{
		// The assigned value is capture group 1 so the placeholder filter
		// can inspect it; the keyword group is non-capturing. Same match
		// set as the spec's regexp — only the grouping differs.
		name:               "generic_assignment",
		re:                 regexp.MustCompile(`(?i)\b(?:api[_-]?key|secret|token|password|passwd|client_secret)\b\s*[:=]\s*["']?([A-Za-z0-9\-_.+/=]{12,})`),
		filterPlaceholders: true,
	},
}

// placeholderValueRe excludes obviously-placeholder assignment values from
// generic_assignment. It is a SEPARATE, anchored, case-insensitive regexp:
// the (?i) on generic_assignment does not cover it ("XXXXXXXXXXXXXXXX" is
// the case-isolating fixture). The \*+ and <.*> alternatives never fire on
// captured values ('*' and '<' are outside the value character class) and
// are kept for spec fidelity and documentation.
var placeholderValueRe = regexp.MustCompile(`(?i)^(your[_-]|xxx+|placeholder|changeme|example|test|dummy|none|null|true|false|\*+|<.*>|redacted)`)

// Findings scans the ADDED lines of a unified diff — lines starting with
// '+', excluding '+++' file headers — for the MVP secret table. Hunk
// headers ('@@'), '---' headers, context (' ') and removed ('-') lines are
// never scanned: they are pre-existing repo content, not introduced by
// this run.
//
// Each offending line contributes exactly one finding (the first table
// rule that matches wins); results come back in ascending line order.
// Whether the return is nil or empty when clean is not part of the
// contract — only its length is.
func Findings(diff string) []Finding {
	var findings []Finding
	for i, line := range strings.Split(diff, "\n") {
		if !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		if name, ok := matchLine(line); ok {
			findings = append(findings, Finding{Pattern: name, Line: i + 1})
		}
	}
	return findings
}

// ScanText scans EVERY line of arbitrary text for the MVP secret table —
// the event-payload path (S8 review M-1): pod-reported log/stage_output
// content reaches the timeline read surface, so unlike Findings there is
// no added-line filter — the whole text is untrusted. Same match-then-
// filter semantics, same one-finding-per-line rule, same redacted
// Finding shape.
func ScanText(text string) []Finding {
	var findings []Finding
	for i, line := range strings.Split(text, "\n") {
		if name, ok := matchLine(line); ok {
			findings = append(findings, Finding{Pattern: name, Line: i + 1})
		}
	}
	return findings
}

// matchLine returns the name of the first table rule matching the added
// line, applying the generic_assignment placeholder exclusion: match
// first, then test the captured value against placeholderValueRe (RE2 has
// no lookahead, so the exclusion is a match-then-filter step, not a
// negative lookahead in the rule regexp).
func matchLine(line string) (string, bool) {
	for _, rule := range patternRules {
		m := rule.re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if rule.filterPlaceholders && placeholderValueRe.MatchString(m[1]) {
			continue
		}
		return rule.name, true
	}
	return "", false
}
