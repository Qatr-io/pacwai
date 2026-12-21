package domain

// validatePreferredAgent is the allow-list gate between the account
// preference and the session runner: the stored value is later handed to the
// pod launch (SessionRequest.PreferredAgent → PACWAI_PREFERRED_AGENT), so
// anything not on the list must be rejected BEFORE it reaches the database or
// the pod environment. The value must never be an arbitrary string from the
// browser.
//
// This is the strictness companion to the base allow-list test in
// sessions_test.go (TestValidatePreferredAgent): it pins the exact-match
// contract — case sensitivity and no surrounding whitespace — so a future
// loosening (strings.EqualFold, TrimSpace) cannot slip a lookalike runtime
// through to the pod env. Pure-function test, no DB, the house pattern of
// TestValidateGitRef.

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestValidatePreferredAgentStrictAllowList(t *testing.T) {
	// The only runtime the session image ships today.
	if err := validatePreferredAgent(models.PreferredAgentOpenCode); err != nil {
		t.Errorf("validatePreferredAgent(%q) = %v, want nil", models.PreferredAgentOpenCode, err)
	}

	// Everything else is rejected: other runtimes, case variants, and values
	// with surrounding whitespace (the pod env must carry exactly the
	// allow-listed token, never a lookalike).
	invalid := []string{
		"",
		"claude",
		"claude-code",
		"codex",
		"OpenCode",    // case-sensitive match only
		"OPENCODE",    // case-sensitive match only
		"opencode ",   // trailing space
		" opencode",   // leading space
		"opencode\n",  // trailing newline
		"opencode;rm", // command separator
	}
	for _, agent := range invalid {
		if err := validatePreferredAgent(agent); err == nil {
			t.Errorf("validatePreferredAgent(%q) = nil, want an error", agent)
		}
	}
}
