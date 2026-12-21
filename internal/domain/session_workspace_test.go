package domain

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/org"
	"github.com/Qatr-io/pacwai/internal/runner"
)

func TestMapWorkspaceErrorContentNotText(t *testing.T) {
	err := mapWorkspaceError("read session workspace file", fmt.Errorf("wrapped: %w", runner.ErrWorkspaceContentNotText))
	var domainErr *org.Error
	if !errors.As(err, &domainErr) {
		t.Fatalf("mapWorkspaceError() error = %T %v, want *org.Error", err, err)
	}
	if domainErr.Kind != org.ErrInvalid {
		t.Fatalf("mapWorkspaceError() kind = %v, want ErrInvalid (422)", domainErr.Kind)
	}
	if !strings.Contains(domainErr.Message, "not_text") {
		t.Fatalf("mapWorkspaceError() message = %q, want stable not_text token", domainErr.Message)
	}
}

func TestSplitSessionChangesIgnoresHeadingMentionInProse(t *testing.T) {
	body := "Discuss ## Session changes in this summary\n\n" + sessionChangesBlock("diff --git a/old.txt b/old.txt\n")
	head, _, hadBlock := splitSessionChanges(body)
	if !hadBlock {
		t.Fatal("splitSessionChanges() did not find the generated block")
	}
	if !strings.Contains(head, "Discuss ## Session changes in this summary") {
		t.Fatalf("splitSessionChanges() treated a prose mention as the block: head=%q", head)
	}
}

func TestSessionChangesBlockReplacement(t *testing.T) {
	original := "Summary\n\n" + sessionChangesBlock("diff --git a/old.txt b/old.txt\n") + "\n\nOwner note"
	head, tail, hadBlock := splitSessionChanges(original)
	if !hadBlock {
		t.Fatal("splitSessionChanges() did not find the existing block")
	}
	updated := sessionSeedBody(head, sessionChangesBlock("diff --git a/new.txt b/new.txt\n"), tail)
	if strings.Count(updated, sessionChangesHeading) != 1 {
		t.Fatalf("re-push body has %d session blocks, want 1: %q", strings.Count(updated, sessionChangesHeading), updated)
	}
	if !strings.Contains(updated, "a/new.txt") || strings.Contains(updated, "a/old.txt") {
		t.Fatalf("re-push body did not replace the reviewed diff: %q", updated)
	}
	if !strings.HasSuffix(updated, "Owner note") {
		t.Fatalf("re-push body lost owner prose after the block: %q", updated)
	}
}
