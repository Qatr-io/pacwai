package domain

// S11a-ii: the git-ref validation gate. A session ref is about to be handed
// to a pod that feeds it to clone/checkout, so anything a shell or a git
// revision-walker could misuse must be rejected. These are pure-function
// tests (no DB).

import (
	"strings"
	"testing"
)

func TestValidateGitRef(t *testing.T) {
	valid := []string{
		"",                    // empty = default branch
		"main",                // plain branch
		"feature/x",           // namespaced branch
		"v1.2.3",              // tag with dots
		"abc123def456",        // commit sha
		"release-2024",        // dash
		"a",                   // single char
		"user/feature.name_1", // mixed legal chars
		"origin/side",         // slash + letters
	}
	for _, ref := range valid {
		if err := validateGitRef(ref); err != nil {
			t.Errorf("validateGitRef(%q) = %v, want nil", ref, err)
		}
	}

	invalid := []string{
		"-main",          // leading dash (flag injection)
		".hidden",        // leading dot
		"/abs",           // leading slash
		"trailing/",      // trailing slash
		"foo..bar",       // range operator
		"foo.lock",       // lockfile suffix
		"foo bar",        // space
		"foo;rm -rf /",   // command separator
		"foo$(whoami)",   // command substitution
		"foo|bar",        // pipe
		"foo&bar",        // background
		"foo`bar`",       // backtick substitution
		"foo\nbar",       // newline
		"foo~1",          // revision walker
		"foo^2",          // revision caret
		"HEAD@{0}",       // reflog selector
		"foo*bar",        // glob
		"foo?bar",        // glob
		"[foo]",          // glob bracket
		"foo\\bar",       // backslash
		"foo:bar",        // pathspec separator
		strings.Repeat("a", 257), // over the length cap
	}
	for _, ref := range invalid {
		if err := validateGitRef(ref); err == nil {
			t.Errorf("validateGitRef(%q) = nil, want an error", ref)
		}
	}
}