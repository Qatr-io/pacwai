package runner

// S11b contract tests for the session workspace file API. These tests use only
// MockSession: the contract is deliberately observable through public methods
// and must work without a Kubernetes cluster.

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
)

// The compile-time assertions pin the S11b public shape before any behavior is
// exercised. MockSession must satisfy the new workspace seam in addition to its
// existing SessionRunner lifecycle contract.
var (
	_ SessionWorkspaceRunner = (*MockSession)(nil)
	_                        = WorkspaceEntry{Path: "README.md", Dir: false, Size: 7}
	_                        = WorkspaceFile{Path: "README.md", Content: "# Pacwai\n", Size: 8}
)

func startSessionWorkspace(t *testing.T, sessionID string) (*MockSession, string, string) {
	t.Helper()

	m := NewMockSession()
	ns, pod, err := m.StartSession(context.Background(), SessionRequest{
		SessionID:     sessionID,
		WorkspaceSlug: "acme",
	})
	if err != nil {
		t.Fatalf("StartSession(%q) = %v, want nil", sessionID, err)
	}
	return m, ns, pod
}

func assertWorkspaceError(t *testing.T, operation, path string, err, want error) {
	t.Helper()

	if !errors.Is(err, want) {
		t.Errorf("%s(%q) error = %v, want errors.Is %v", operation, path, err, want)
	}
}

func TestSessionWorkspaceValidatePath(t *testing.T) {
	valid := []struct {
		name      string
		path      string
		allowRoot bool
	}{
		{"file", "README.md", false},
		{"nested file", "src/internal/runner/session.go", false},
		{"root when allowed", ".", true},
		{"empty root when allowed", "", true},
		{"similar config directory", ".config/editor/settings.json", false},
		{"similar cache directory", ".cache/user-project/settings.json", false},
		{"similar vscode directory", ".vscode-server-data/settings.json", false},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if err := ValidateSessionWorkspacePath(tc.path, tc.allowRoot); err != nil {
				t.Errorf("ValidateSessionWorkspacePath(%q, %v) = %v, want nil", tc.path, tc.allowRoot, err)
			}
		})
	}

	invalid := []struct {
		name      string
		path      string
		allowRoot bool
	}{
		{"empty path", "", false},
		{"parent traversal", "../escape.txt", false},
		{"nested traversal", "docs/../../escape.txt", false},
		{"traversal through current directory", "./../escape.txt", false},
		{"current directory segment", "./notes.txt", false},
		{"empty path segment", "notes//escape.txt", false},
		{"trailing slash", "notes/", false},
		{"leading dash", "-output=/tmp/escape.txt", false},
		{"newline", "notes\nescape.txt", false},
		{"tab", "notes\tescape.txt", false},
		{"carriage return", "notes\rescape.txt", false},
		{"absolute path", "/workspace/escape.txt", false},
		{"absolute root", "/", false},
		{"backslash", `notes\escape.txt`, false},
		{"NUL byte", "notes\x00escape.txt", false},
		{"root when not allowed", ".", false},
		{"vscode server directory", ".vscode-server", true},
		{"vscode server file", ".vscode-server/data/settings.json", true},
		{"openvscode server directory", ".openvscode-server", true},
		{"openvscode server data directory", ".openvscode-server-data", true},
		{"opencode config directory", ".config/opencode", true},
		{"opencode config file", ".config/opencode/cli.json", true},
		{"opencode xdg data", ".local/share/opencode/storage.json", true},
		{"opencode xdg state", ".local/state/opencode/session.json", true},
		{"opencode xdg cache", ".cache/opencode/cache.db", true},
		{"openvscode device cache", ".cache/Microsoft/DeveloperTools/deviceid", true},
		{"temporary state", ".tmp/state", true},
		{"git metadata", ".git/config", true},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := ValidateSessionWorkspacePath(tc.path, tc.allowRoot)
			assertWorkspaceError(t, "ValidateSessionWorkspacePath", tc.path, err, ErrInvalidWorkspacePath)
		})
	}
}

func TestSessionWorkspaceMockRejectsInvalidPaths(t *testing.T) {
	m, ns, pod := startSessionWorkspace(t, "ses_workspace_invalid")
	ctx := context.Background()

	invalid := []string{
		"../escape.txt",
		"docs/../../escape.txt",
		"/workspace/escape.txt",
		`notes\escape.txt`,
		"notes\x00escape.txt",
		"-output=/tmp/escape.txt",
		"notes\nescape.txt",
		"notes//escape.txt",
		".vscode-server/data/settings.json",
		".openvscode-server/data/settings.json",
		".openvscode-server-data/settings.json",
		".config/opencode/cli.json",
	}
	for _, badPath := range invalid {
		t.Run(badPath, func(t *testing.T) {
			operations := []struct {
				name string
				call func() error
			}{
				{"ListSessionFiles", func() error { _, err := m.ListSessionFiles(ctx, ns, pod, badPath); return err }},
				{"ReadSessionFile", func() error { _, err := m.ReadSessionFile(ctx, ns, pod, badPath); return err }},
				{"WriteSessionFile", func() error { _, err := m.WriteSessionFile(ctx, ns, pod, badPath, "content"); return err }},
				{"DeleteSessionFile", func() error { return m.DeleteSessionFile(ctx, ns, pod, badPath) }},
				{"DiscardSessionFiles", func() error { return m.DiscardSessionFiles(ctx, ns, pod, badPath) }},
			}
			for _, op := range operations {
				t.Run(op.name, func(t *testing.T) {
					assertWorkspaceError(t, op.name, badPath, op.call(), ErrInvalidWorkspacePath)
				})
			}
		})
	}
}

func TestSessionWorkspaceMockFileRoundtripAndDelete(t *testing.T) {
	m, ns, pod := startSessionWorkspace(t, "ses_workspace_roundtrip")
	ctx := context.Background()
	const (
		dir     = "notes"
		file    = "hello.txt"
		content = "hello workspace\n"
	)

	written, err := m.WriteSessionFile(ctx, ns, pod, dir+"/"+file, content)
	if err != nil {
		t.Fatalf("WriteSessionFile = %v, want nil", err)
	}
	if written.Path != dir+"/"+file {
		t.Errorf("WriteSessionFile().Path = %q, want %q", written.Path, dir+"/"+file)
	}
	if written.Content != content {
		t.Errorf("WriteSessionFile().Content = %q, want %q", written.Content, content)
	}
	if written.Size != int64(len(content)) {
		t.Errorf("WriteSessionFile().Size = %d, want %d", written.Size, len(content))
	}

	read, err := m.ReadSessionFile(ctx, ns, pod, dir+"/"+file)
	if err != nil {
		t.Fatalf("ReadSessionFile = %v, want nil", err)
	}
	if read.Path != written.Path || read.Content != content || read.Size != written.Size {
		t.Errorf("ReadSessionFile = %+v, want the written file %+v", read, written)
	}

	entries, err := m.ListSessionFiles(ctx, ns, pod, dir)
	if err != nil {
		t.Fatalf("ListSessionFiles(%q) = %v, want nil", dir, err)
	}
	var listed *WorkspaceEntry
	for i := range entries {
		if path.Base(entries[i].Path) == file {
			listed = &entries[i]
			break
		}
	}
	if listed == nil {
		t.Fatalf("ListSessionFiles(%q) = %+v, want an entry for %q", dir, entries, file)
	}
	if listed.Dir {
		t.Errorf("ListSessionFiles(%q) entry %q has Dir=true, want a file", dir, listed.Path)
	}
	if listed.Size != int64(len(content)) {
		t.Errorf("ListSessionFiles(%q) entry %q Size = %d, want %d", dir, listed.Path, listed.Size, len(content))
	}

	updatedContent := "updated workspace\n"
	if _, err := m.WriteSessionFile(ctx, ns, pod, dir+"/"+file, updatedContent); err != nil {
		t.Fatalf("replacing WriteSessionFile = %v, want nil", err)
	}
	updated, err := m.ReadSessionFile(ctx, ns, pod, dir+"/"+file)
	if err != nil {
		t.Fatalf("ReadSessionFile after replacement = %v, want nil", err)
	}
	if updated.Content != updatedContent || updated.Size != int64(len(updatedContent)) {
		t.Errorf("ReadSessionFile after replacement = %+v, want updated content and size", updated)
	}

	if err := m.DeleteSessionFile(ctx, ns, pod, dir+"/"+file); err != nil {
		t.Fatalf("DeleteSessionFile = %v, want nil", err)
	}
	_, err = m.ReadSessionFile(ctx, ns, pod, dir+"/"+file)
	assertWorkspaceError(t, "ReadSessionFile after delete", dir+"/"+file, err, ErrWorkspaceFileNotFound)

	err = m.DeleteSessionFile(ctx, ns, pod, dir+"/"+file)
	assertWorkspaceError(t, "DeleteSessionFile after delete", dir+"/"+file, err, ErrWorkspaceFileNotFound)
}

func TestSessionWorkspaceMockDiscard(t *testing.T) {
	m, ns, pod := startSessionWorkspace(t, "ses_workspace_discard")
	ctx := context.Background()
	const path = "changes/discard-me.txt"

	if _, err := m.WriteSessionFile(ctx, ns, pod, path, "temporary work\n"); err != nil {
		t.Fatalf("WriteSessionFile = %v, want nil", err)
	}
	if err := m.DiscardSessionFiles(ctx, ns, pod, "."); err != nil {
		t.Fatalf("DiscardSessionFiles = %v, want nil", err)
	}

	_, err := m.ReadSessionFile(ctx, ns, pod, path)
	assertWorkspaceError(t, "ReadSessionFile after discard", path, err, ErrWorkspaceFileNotFound)

	// The UI can discard the selected file rather than its containing
	// directory. Match the Kubernetes behaviour: remove the exact path, but
	// leave a sibling untouched.
	const sibling = "changes/keep.txt"
	if _, err := m.WriteSessionFile(ctx, ns, pod, path, "temporary work\n"); err != nil {
		t.Fatalf("WriteSessionFile(exact discard) = %v, want nil", err)
	}
	if _, err := m.WriteSessionFile(ctx, ns, pod, sibling, "keep me\n"); err != nil {
		t.Fatalf("WriteSessionFile(sibling) = %v, want nil", err)
	}
	if err := m.DiscardSessionFiles(ctx, ns, pod, path); err != nil {
		t.Fatalf("DiscardSessionFiles(exact file) = %v, want nil", err)
	}
	_, err = m.ReadSessionFile(ctx, ns, pod, path)
	assertWorkspaceError(t, "ReadSessionFile after exact-file discard", path, err, ErrWorkspaceFileNotFound)
	kept, err := m.ReadSessionFile(ctx, ns, pod, sibling)
	if err != nil || kept.Content != "keep me\n" {
		t.Fatalf("ReadSessionFile(sibling) = %+v, %v; want sibling preserved", kept, err)
	}
}

func TestSessionWorkspaceMockIsPerSession(t *testing.T) {
	m, ns, podA := startSessionWorkspace(t, "ses_workspace_a")
	_, _, podB := startSessionWorkspace(t, "ses_workspace_b")
	ctx := context.Background()
	const file = "shared.txt"

	if _, err := m.WriteSessionFile(ctx, ns, podA, file, "session A\n"); err != nil {
		t.Fatalf("WriteSessionFile(session A) = %v, want nil", err)
	}

	got, err := m.ReadSessionFile(ctx, ns, podB, file)
	assertWorkspaceError(t, "ReadSessionFile(session B)", file, err, ErrWorkspaceFileNotFound)
	if got.Path != "" || got.Content != "" || got.Size != 0 {
		t.Errorf("ReadSessionFile(session B) = %+v, want a zero WorkspaceFile", got)
	}

	entries, err := m.ListSessionFiles(ctx, ns, podB, ".")
	if err != nil {
		t.Fatalf("ListSessionFiles(session B) = %v, want nil", err)
	}
	for _, entry := range entries {
		if path.Base(entry.Path) == file {
			t.Fatalf("ListSessionFiles(session B) = %+v, leaked session A file", entries)
		}
	}
}

func TestSessionWorkspaceMockNotReadyBeforeStart(t *testing.T) {
	m := NewMockSession()
	ctx := context.Background()
	const ns, pod = "pacwai-mock", "ses-not-started"

	operations := []struct {
		name string
		call func() error
	}{
		{"ListSessionFiles", func() error { _, err := m.ListSessionFiles(ctx, ns, pod, "."); return err }},
		{"ReadSessionFile", func() error { _, err := m.ReadSessionFile(ctx, ns, pod, "file.txt"); return err }},
		{"WriteSessionFile", func() error { _, err := m.WriteSessionFile(ctx, ns, pod, "file.txt", "content"); return err }},
		{"DeleteSessionFile", func() error { return m.DeleteSessionFile(ctx, ns, pod, "file.txt") }},
		{"DiscardSessionFiles", func() error { return m.DiscardSessionFiles(ctx, ns, pod, ".") }},
		{"SessionWorkspaceDiff", func() error { _, err := m.SessionWorkspaceDiff(ctx, ns, pod); return err }},
	}
	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			assertWorkspaceError(t, op.name, pod, op.call(), ErrSessionWorkspaceNotReady)
		})
	}
}

func TestSessionWorkspaceMockDiffIncludesAddedFileWithoutInternalState(t *testing.T) {
	m, ns, pod := startSessionWorkspace(t, "ses_workspace_diff")
	ctx := context.Background()
	const (
		file    = "changes/added-file.txt"
		content = "added from the session workspace\n"
	)

	if _, err := m.WriteSessionFile(ctx, ns, pod, file, content); err != nil {
		t.Fatalf("WriteSessionFile = %v, want nil", err)
	}
	diff, err := m.SessionWorkspaceDiff(ctx, ns, pod)
	if err != nil {
		t.Fatalf("SessionWorkspaceDiff = %v, want nil", err)
	}
	if !strings.Contains(diff, file) {
		t.Errorf("SessionWorkspaceDiff = %q, want it to mention added file %q", diff, file)
	}

	// The diff is a public, human-readable patch. It must not serialize the
	// mock's in-memory representation or leak the synthetic session coordinates.
	for _, forbidden := range []string{"map[", "sync.", "WorkspaceFile", "SessionWorkspaceRunner", ns, pod} {
		if strings.Contains(diff, forbidden) {
			t.Errorf("SessionWorkspaceDiff = %q, must not expose internal state %q", diff, forbidden)
		}
	}
}
