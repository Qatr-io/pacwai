// S11b: the session workspace file API — the seam the editor/agent UI uses to
// list, read, write and delete the files of ONE session's workspace, to discard
// its changes, and to read the workspace diff against the session baseline.
//
// Two implementations live here and must answer the same questions the same
// way wherever the answer is observable:
//
//   - MockSession (session.go plus the mock half of this file) keeps one
//     in-memory workspace per (namespace, pod). It is the dev/CI/smoke path and
//     needs no cluster.
//   - K8sSession runs real commands inside the session pod over pods/exec
//     (see the exec section below).
//
// The path contract is the security boundary, not a convenience. Every entry
// point takes a workspace-RELATIVE path and runs it through
// ValidateSessionWorkspacePath before anything else: no absolute paths, no
// backslashes, no "." / ".." segments, no control characters, no leading "-",
// no unbounded length, and never the IDE/OpenCode state directories the session
// image keeps inside /workspace (see workspaceProtectedPrefixes). The K8s side
// then resolves the path with realpath and re-checks containment, so a symlink
// the agent planted inside the workspace cannot redirect a read or a write
// outside /workspace or into that protected state.
//
// Nothing here ever returns a command's stderr or a file's bytes inside an
// error: the API turns these errors into HTTP statuses, and an error string is
// logged. Failures are typed sentinels plus coordinates, nothing else.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	clientexec "k8s.io/client-go/util/exec"
)

// WorkspaceEntry is one directory listing row: a path relative to the workspace
// root, whether it is a directory, and its size in bytes (0 for a directory —
// the mock has no notion of a directory's own size and neither does a listing
// row need one).
type WorkspaceEntry struct {
	Path string
	Dir  bool
	Size int64
}

// WorkspaceFile is one file's content. Size is the byte length of Content, so a
// caller can render it without re-measuring; it is the same value ListSessionFiles
// reports for the same path.
type WorkspaceFile struct {
	Path    string
	Content string
	Size    int64
}

// SessionWorkspaceRunner is the S11b file API over one session's workspace.
// Implementations must be safe for concurrent use.
//
// Every method that takes a path validates it first and wraps
// ErrInvalidWorkspacePath on rejection; every method wraps
// ErrSessionWorkspaceNotReady when the session is not running (never started,
// already stopped, or — on Kubernetes — a pod that is missing, not Running, or
// not the session pod the coordinates name). Reads and deletes of a path that
// does not exist wrap ErrWorkspaceFileNotFound.
//
// The path argument is workspace-relative: "." is the workspace root and is
// accepted only where the operation makes sense against a directory (listing,
// discarding), never for a single file.
type SessionWorkspaceRunner interface {
	// ListSessionFiles lists the immediate children of path (one level, not a
	// walk). Paths are returned relative to the workspace root, directories
	// first, then lexicographically, capped at the runner's list bound.
	ListSessionFiles(ctx context.Context, namespace, pod, path string) ([]WorkspaceEntry, error)
	// ReadSessionFile returns one file's content, capped at the runner's file
	// bound (ErrWorkspaceTooLarge past it).
	ReadSessionFile(ctx context.Context, namespace, pod, path string) (WorkspaceFile, error)
	// WriteSessionFile writes content to path, creating missing parent
	// directories, and returns the file as now stored.
	WriteSessionFile(ctx context.Context, namespace, pod, path, content string) (WorkspaceFile, error)
	// DeleteSessionFile removes one file. It does not remove directories.
	DeleteSessionFile(ctx context.Context, namespace, pod, path string) error
	// DiscardSessionFiles throws away every change under path: tracked files go
	// back to the session baseline and untracked files under path are removed.
	// path may be "." (the whole workspace); protected state is never touched.
	DiscardSessionFiles(ctx context.Context, namespace, pod, path string) error
	// SessionWorkspaceDiff returns a unified-style text patch of the workspace
	// against its baseline, including untracked files and excluding protected
	// state. It is human-readable output for the UI, bounded by the runner's
	// diff bound.
	SessionWorkspaceDiff(ctx context.Context, namespace, pod string) (string, error)
}

// Both implementations satisfy the seam. Asserting it in the production file
// (and not only in a test) is what keeps the Kubernetes commands and the mock
// from drifting apart: the compiler refuses the package the moment one of them
// stops answering the contract.
var (
	_ SessionWorkspaceRunner = (*K8sSession)(nil)
	_ SessionWorkspaceRunner = (*MockSession)(nil)
)

// The S11b failure sentinels. The API maps them to statuses; callers match on
// errors.Is and never on error text.
var (
	// ErrSessionWorkspaceNotReady is the transient "this session cannot serve
	// workspace operations right now": not started, stopped, or (on Kubernetes)
	// a pod that is missing, not Running, or not labelled as the session the
	// coordinates name. Retry, do not fail the request permanently.
	ErrSessionWorkspaceNotReady = errors.New("session workspace not ready")
	// ErrWorkspaceFileNotFound is the missing-path answer for reads and deletes.
	ErrWorkspaceFileNotFound = errors.New("workspace file not found")
	// ErrInvalidWorkspacePath is the path-contract rejection (see
	// ValidateSessionWorkspacePath). It is a client error, not a server fault.
	ErrInvalidWorkspacePath = errors.New("invalid workspace path")
	// ErrWorkspaceNotARepo means the session's workspace has no git baseline to
	// diff or discard against — the session image has not finished (or failed
	// to) initialize one. Diff and discard cannot pretend success without it.
	ErrWorkspaceNotARepo = errors.New("session workspace is not a git repository")
	// ErrWorkspaceTooLarge means the content or the generated patch crossed a
	// bound (a file over the file bound, or a response that would not be
	// bounded). It is typed so the API can answer 413 instead of a 500, and it
	// is never a silent truncation: a diff that does not fit is refused whole.
	ErrWorkspaceTooLarge = errors.New("session workspace content exceeds its bound")
	// ErrWorkspaceContentNotText means the bytes are not UTF-8 text: a NUL
	// byte, or a sequence that is not valid UTF-8. The workspace file API is a
	// TEXT editor — reading such a file would hand a lossy string to a browser,
	// and writing one would let the editor overwrite a binary file with
	// mojibake. Both directions are refused, typed, so the API answers 422.
	ErrWorkspaceContentNotText = errors.New("session workspace content is not UTF-8 text")
)

// The S11b bounds. They exist because every one of these values crosses a
// process boundary the control plane does not fully control: a session's
// workspace is written by the user's agent, and the response is rendered by a
// browser. Unbounded, any of them is a memory or latency weapon.
const (
	// maxWorkspaceFileBytes bounds one file's content (read and write).
	maxWorkspaceFileBytes = 512 * 1024
	// maxWorkspaceDiffBytes bounds a rendered workspace diff.
	maxWorkspaceDiffBytes = 256 * 1024
	// maxWorkspaceListEntries bounds one directory listing.
	maxWorkspaceListEntries = 200
	// maxWorkspaceExecOutputBytes bounds one command's stdout inside the pod.
	maxWorkspaceExecOutputBytes = 1024 * 1024
	// maxWorkspacePathBytes bounds a validated path. It is generous (a path is
	// a few hundred bytes at most in practice) and exists so a hostile caller
	// cannot make the runner allocate or echo an unbounded string.
	maxWorkspacePathBytes = 4096
	// maxWorkspaceBinaryProbeBytes is how far into a file the runner looks for a
	// NUL before calling it binary (the same idea as git's own heuristic).
	maxWorkspaceBinaryProbeBytes = 8000
)

// workspaceRootRel is the workspace root as a relative path: the only spelling
// of "the whole workspace" the API accepts, and only where a directory is
// expected (listing, discarding).
const workspaceRootRel = "."

// ValidateSessionWorkspacePath reports whether p is a safe workspace-relative
// path, rejecting everything that could escape the workspace, reach the IDE's
// own state, or be mistaken for a command-line option. allowRoot admits "." and
// "" (the workspace root), which only directory-shaped operations need.
//
// Rejected: absolute paths, backslashes, NUL and other control characters,
// "." / ".." segments, empty segments (a leading, trailing or doubled slash),
// a leading "-", a path longer than maxWorkspacePathBytes, the root when
// allowRoot is false, and any path under the protected state below.
//
// Lookalikes are deliberately NOT rejected: ".config/editor/…" and
// ".vscode-server-data/…" are ordinary user files. The protected set matches on
// whole path segments, never on a string prefix.
func ValidateSessionWorkspacePath(p string, allowRoot bool) error {
	_, err := cleanWorkspaceRelPath(p, allowRoot)
	return err
}

// cleanWorkspaceRelPath is ValidateSessionWorkspacePath plus the normalized
// path: "" normalizes to "." when the root is allowed, everything else is
// returned as-is (the rejected shapes are exactly the ones that would need
// cleaning, so a valid path is already clean).
func cleanWorkspaceRelPath(p string, allowRoot bool) (string, error) {
	if len(p) > maxWorkspacePathBytes {
		return "", fmt.Errorf("workspace path exceeds %d bytes: %w", maxWorkspacePathBytes, ErrInvalidWorkspacePath)
	}
	if p == "" {
		if !allowRoot {
			return "", fmt.Errorf("workspace path is empty and the workspace root is not allowed here: %w", ErrInvalidWorkspacePath)
		}
		return workspaceRootRel, nil
	}
	if p == workspaceRootRel {
		if !allowRoot {
			return "", fmt.Errorf("the workspace root is not allowed here: %w", ErrInvalidWorkspacePath)
		}
		return workspaceRootRel, nil
	}
	if strings.ContainsRune(p, '\\') {
		// A backslash is a path separator on Windows and a literal on POSIX.
		// Accepting it would let one caller's path mean two things.
		return "", fmt.Errorf("workspace path contains a backslash: %w", ErrInvalidWorkspacePath)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("workspace path must be relative to the workspace root: %w", ErrInvalidWorkspacePath)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			// Control characters (NUL included) would truncate the path in
			// some consumers and are never legitimate in a file name here.
			return "", fmt.Errorf("workspace path contains a control character: %w", ErrInvalidWorkspacePath)
		}
	}
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("workspace path is not valid UTF-8: %w", ErrInvalidWorkspacePath)
	}
	segments := strings.Split(p, "/")
	for i, segment := range segments {
		if segment == "" {
			// A leading, trailing or doubled slash: the path is malformed and
			// its meaning would differ between the validator and the pod.
			return "", fmt.Errorf("workspace path has an empty segment: %w", ErrInvalidWorkspacePath)
		}
		if segment == "." || segment == ".." {
			return "", fmt.Errorf("workspace path has a %q segment: %w", segment, ErrInvalidWorkspacePath)
		}
		if i == 0 && strings.HasPrefix(segment, "-") {
			// Never hand a command a first argument that reads as a flag.
			return "", fmt.Errorf("workspace path must not start with %q: %w", "-", ErrInvalidWorkspacePath)
		}
	}
	if workspacePathProtected(segments) {
		return "", fmt.Errorf("workspace path is protected session state: %w", ErrInvalidWorkspacePath)
	}
	return p, nil
}

// workspaceProtected is the state inside /workspace that the session image owns
// and the user's file API must never read, write, delete or diff: the VS Code
// server's own installation and data, OpenCode's config/data/state/cache, the
// agent's temp dir, and the git metadata. Touching any of it from the file API
// would let a UI (or a prompt-injected agent) corrupt the very session it is
// running in.
//
// Matching is on WHOLE segments, so the legitimate lookalikes the entrypoint
// does not create — ".config/editor/…", ".vscode-server-data/…" — stay usable.
var workspaceProtectedPrefixes = [][]string{
	{".openvscode-server"},
	{".openvscode-server-data"},
	{".vscode-server"},
	{".config", "opencode"},
	// The entrypoint maintains the session's ONE global git configuration at
	// this fixed path (plan §6) and the pod exports it as GIT_CONFIG_GLOBAL,
	// so the file API must never read, write, delete or diff through it —
	// its safe.directory entries decide which repositories git trusts. The
	// protection is for the global Git configuration, not for every .config
	// path: sibling descendants such as ".config/editor/…" stay ordinary
	// user files.
	{".config", "git"},
	{".local", "share", "opencode"},
	{".local", "state", "opencode"},
	{".cache", "opencode"},
	// OpenVSCode writes its device identity below the XDG cache root. This is
	// generated editor state, not a user project file, and must not become
	// seed content merely because it is not under .cache/opencode.
	{".cache", "Microsoft"},
	{".tmp"},
}

// workspacePathProtected reports whether a validated path's segments land in
// protected state. ".git" is protected at ANY depth, not just the root: a
// nested one belongs to a submodule and is repository metadata, never a file
// the editor API should be writing.
func workspacePathProtected(segments []string) bool {
	for _, segment := range segments {
		if segment == ".git" {
			return true
		}
	}
	for _, prefix := range workspaceProtectedPrefixes {
		if len(segments) >= len(prefix) && slices.Equal(segments[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

// workspacePathIsProtectedString is the path-shaped form of the check, for
// callers that already hold a validated relative path (the Kubernetes side
// checks the path it is ABOUT to resolve, and the paths a listing or a diff
// walked over before returning them).
func workspacePathIsProtectedString(rel string) bool {
	if rel == "" || rel == workspaceRootRel {
		return false
	}
	return workspacePathProtected(strings.Split(rel, "/"))
}

// validateWorkspaceContent is the text-only rule for file bodies, applied in
// both directions: a write is refused before it can overwrite a binary file
// with mojibake, and a read is refused rather than returning a lossy string.
// NUL is checked explicitly because it is valid UTF-8 and would otherwise slip
// through utf8.ValidString.
func validateWorkspaceContent(content string) error {
	if strings.ContainsRune(content, 0) {
		return fmt.Errorf("session workspace content contains a NUL byte: %w", ErrWorkspaceContentNotText)
	}
	if !utf8.ValidString(content) {
		return fmt.Errorf("session workspace content is not valid UTF-8: %w", ErrWorkspaceContentNotText)
	}
	return nil
}

// workspaceAbsPath maps a validated relative path onto the pod's workspace
// mount. The mount is an absolute path that cannot start with "-", so every
// command the runner builds from it is unambiguous.
func workspaceAbsPath(rel string) string {
	if rel == workspaceRootRel {
		return workspaceMount
	}
	return workspaceMount + "/" + rel
}

// workspaceRelPath maps a resolved path under the workspace mount back onto a
// workspace-relative path, reporting false when the path is not inside the
// workspace at all. This is the containment check the K8s side runs after
// realpath: lexical prefixing is not enough, because a symlink component can
// resolve outside the mount.
func workspaceRelPath(abs string) (string, bool) {
	if abs == workspaceMount {
		return workspaceRootRel, true
	}
	if !strings.HasPrefix(abs, workspaceMount+"/") {
		return "", false
	}
	rel := strings.TrimPrefix(abs, workspaceMount+"/")
	if rel == "" || workspacePathIsProtectedString(rel) {
		return "", false
	}
	return rel, true
}

// workspaceLooksBinary applies git's own idea of a binary file: a NUL byte
// early in the content. Binary files are named in a patch but never inlined —
// a diff endpoint that echoes megabytes of image bytes is a denial of service,
// and the bytes would be mojibake in a browser anyway.
func workspaceLooksBinary(content string) bool {
	probe := content
	if len(probe) > maxWorkspaceBinaryProbeBytes {
		probe = probe[:maxWorkspaceBinaryProbeBytes]
	}
	return strings.ContainsRune(probe, 0)
}

// workspaceNewFilePatch renders one added file as a unified-style patch, the
// same shape git produces for a new file. The mock and the Kubernetes runner
// share it so a caller sees one format regardless of where the session runs.
func workspaceNewFilePatch(rel, content string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", rel, rel)
	b.WriteString("new file mode 100644\n")
	if workspaceLooksBinary(content) {
		fmt.Fprintf(&b, "Binary files /dev/null and b/%s differ\n", rel)
		return b.String()
	}
	fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", rel)
	lines := workspacePatchLines(content)
	if len(lines) == 0 {
		// An empty file: git emits the header and no hunk.
		return b.String()
	}
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, line := range lines {
		b.WriteString("+" + line + "\n")
	}
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\\ No newline at end of file\n")
	}
	return b.String()
}

// workspacePatchLines splits content into the lines a patch hunk carries: a
// trailing newline terminates the last line rather than starting an empty one.
func workspacePatchLines(content string) []string {
	if content == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(content, "\n"), "\n")
}

// appendWorkspacePatch adds one patch to a diff, refusing — rather than
// truncating — once the diff would cross its bound. A half-written patch is
// worse than no patch: it reads as complete, and a caller that applies it gets
// a corrupt workspace. The bound is therefore a typed failure the API turns
// into workspace_diff_too_large.
func appendWorkspacePatch(dst *strings.Builder, patch string) error {
	if dst.Len()+len(patch) > maxWorkspaceDiffBytes {
		return fmt.Errorf("session workspace diff would exceed the %d byte bound: %w",
			maxWorkspaceDiffBytes, ErrWorkspaceTooLarge)
	}
	dst.WriteString(patch)
	return nil
}

// ---------------------------------------------------------------------------
// MockSession: one in-memory workspace per (namespace, pod)
// ---------------------------------------------------------------------------

// sessionKey is the (namespace, pod) pair a workspace is keyed by: the
// coordinates StartSession hands back and every workspace call carries. Two
// sessions never share an entry, and a session that was stopped and re-started
// gets a fresh one.
type sessionKey struct {
	namespace string
	pod       string
}

// mockSessionWorkspace is one session's in-memory workspace. The map holds
// every file that exists in the session right now, keyed by its
// workspace-relative path; the baseline is empty by construction, so every file
// present is an addition as far as the diff is concerned. That is the honest
// model of a mock session: there is no repository, no HEAD and no history, and
// pretending otherwise would make discard and diff lie about what they did.
type mockSessionWorkspace struct {
	files map[string]string
	// repoRoots are the workspace-relative roots of the session's managed
	// repos — the mock's model of the PACWAI_WORKSPACE_REPOS manifest. They
	// shape LISTINGS only: a root presents itself as a directory in its
	// parent's listing even before any file exists below it, so a started
	// multi-repo session shows the same tree the Kubernetes side would.
	// There is still no git baseline here, so discard keeps its honest
	// remove-the-files semantics.
	repoRoots []string
}

func newMockSessionWorkspace() *mockSessionWorkspace {
	return &mockSessionWorkspace{files: map[string]string{}}
}

// list returns the immediate children of rel (one level, not a walk), as
// workspace-root-relative entries. A path with no children lists nothing — the
// mock has no directory entries of its own, so an empty listing is the truthful
// answer for both "an empty directory" and "a path that does not exist".
func (w *mockSessionWorkspace) list(rel string) []WorkspaceEntry {
	prefix := ""
	if rel != workspaceRootRel {
		prefix = rel + "/"
	}
	seen := make(map[string]WorkspaceEntry, 16)
	for file, content := range w.files {
		rest, ok := strings.CutPrefix(file, prefix)
		if !ok || rest == "" {
			continue
		}
		name, _, isDir := strings.Cut(rest, "/")
		child := prefix + name
		if _, ok := seen[child]; ok {
			// Several files share this parent directory: the child is already
			// listed, and a directory entry carries no size of its own.
			continue
		}
		entry := WorkspaceEntry{Path: child, Dir: isDir}
		if !isDir {
			entry.Size = int64(len(content))
		}
		seen[child] = entry
		if len(seen) >= maxWorkspaceListEntries {
			break
		}
	}
	// Managed repo roots are directories the session presents even before a
	// single file exists below them: synthesise the next path segment of every
	// root that lies below rel, so a started multi-repo session shows its repo
	// tree (plan §4/§6, the mock half of the shared contract). A root's own
	// listing comes from the files below it — workspaceChildBelow declines the
	// exact-root case.
	for _, root := range w.repoRoots {
		child, ok := workspaceChildBelow(root, prefix)
		if !ok {
			continue
		}
		if _, exists := seen[child]; exists {
			continue
		}
		seen[child] = WorkspaceEntry{Path: child, Dir: true}
		if len(seen) >= maxWorkspaceListEntries {
			break
		}
	}
	entries := make([]WorkspaceEntry, 0, len(seen))
	for _, entry := range seen {
		entries = append(entries, entry)
	}
	sortWorkspaceEntries(entries)
	return entries
}

// sortWorkspaceEntries orders a listing the way a file browser wants it:
// directories first, then lexicographically by path.
func sortWorkspaceEntries(entries []WorkspaceEntry) {
	slices.SortFunc(entries, func(a, b WorkspaceEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
}

// mockWorkspaceNotReady is the single "this session cannot serve workspace
// operations" error the mock returns.
func mockWorkspaceNotReady(ns, pod string) error {
	return fmt.Errorf("mock session runner: no workspace for session pod %q in namespace %q: %w",
		pod, ns, ErrSessionWorkspaceNotReady)
}

// mockWorkspace resolves a coordinate to its workspace for a READ-ONLY
// operation. The mock has no cluster to ask, so its answer to "is this session
// running?" is namespace-scoped: a namespace with no started session is not
// ready at all, while a coordinate inside a namespace that IS running simply has
// no files yet (an empty workspace). That keeps the two failure modes apart —
// "the session is not up" (ErrSessionWorkspaceNotReady, retry) versus "that file
// is not there" (ErrWorkspaceFileNotFound) — without the mock inventing a pod
// lifecycle it does not have.
//
// Called under mu.
func (m *MockSession) mockWorkspace(ns, pod string) (*mockSessionWorkspace, error) {
	if !m.namespaceStarted(ns) {
		return nil, mockWorkspaceNotReady(ns, pod)
	}
	if w, ok := m.sessions[sessionKey{namespace: ns, pod: pod}]; ok {
		return w, nil
	}
	// A coordinate this mock has never started: empty, and nothing is created
	// for it — a read must not leave state behind.
	return newMockSessionWorkspace(), nil
}

// mockWritableWorkspace is mockWorkspace for the one operation that has to
// create state: a write to a coordinate the mock has never started (inside a
// namespace that is running) gets a workspace to write into. Reads and deletes
// never create anything. It is called under mu.
func (m *MockSession) mockWritableWorkspace(ns, pod string) (*mockSessionWorkspace, error) {
	key := sessionKey{namespace: ns, pod: pod}
	if !m.namespaceStarted(ns) {
		return nil, mockWorkspaceNotReady(ns, pod)
	}
	if w, ok := m.sessions[key]; ok {
		return w, nil
	}
	w := newMockSessionWorkspace()
	m.sessions[key] = w
	return w, nil
}

// ListSessionFiles implements SessionWorkspaceRunner (mock): the immediate
// children of path, root-relative, directories first.
func (m *MockSession) ListSessionFiles(_ context.Context, ns, pod, path string) ([]WorkspaceEntry, error) {
	rel, err := cleanWorkspaceRelPath(path, true)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWorkspace(ns, pod)
	if err != nil {
		return nil, err
	}
	return w.list(rel), nil
}

// ReadSessionFile implements SessionWorkspaceRunner (mock).
func (m *MockSession) ReadSessionFile(_ context.Context, ns, pod, path string) (WorkspaceFile, error) {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return WorkspaceFile{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWorkspace(ns, pod)
	if err != nil {
		return WorkspaceFile{}, err
	}
	content, ok := w.files[rel]
	if !ok {
		return WorkspaceFile{}, fmt.Errorf("mock session runner: %q does not exist in session %q: %w",
			rel, pod, ErrWorkspaceFileNotFound)
	}
	if len(content) > maxWorkspaceFileBytes {
		return WorkspaceFile{}, fmt.Errorf("mock session runner: %q is larger than %d bytes: %w",
			rel, maxWorkspaceFileBytes, ErrWorkspaceTooLarge)
	}
	if err := validateWorkspaceContent(content); err != nil {
		return WorkspaceFile{}, fmt.Errorf("mock session runner: %q: %w", rel, err)
	}
	return WorkspaceFile{Path: rel, Content: content, Size: int64(len(content))}, nil
}

// WriteSessionFile implements SessionWorkspaceRunner (mock): store the content
// and report the file as now stored. Parent directories are implicit here — the
// mock has no directory entries — so a write never fails on a missing parent.
func (m *MockSession) WriteSessionFile(_ context.Context, ns, pod, path, content string) (WorkspaceFile, error) {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return WorkspaceFile{}, err
	}
	if len(content) > maxWorkspaceFileBytes {
		return WorkspaceFile{}, fmt.Errorf("mock session runner: %q is larger than %d bytes: %w",
			rel, maxWorkspaceFileBytes, ErrWorkspaceTooLarge)
	}
	if err := validateWorkspaceContent(content); err != nil {
		return WorkspaceFile{}, fmt.Errorf("mock session runner: %q: %w", rel, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWritableWorkspace(ns, pod)
	if err != nil {
		return WorkspaceFile{}, err
	}
	w.files[rel] = content
	return WorkspaceFile{Path: rel, Content: content, Size: int64(len(content))}, nil
}

// DeleteSessionFile implements SessionWorkspaceRunner (mock).
func (m *MockSession) DeleteSessionFile(_ context.Context, ns, pod, path string) error {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWorkspace(ns, pod)
	if err != nil {
		return err
	}
	if _, ok := w.files[rel]; !ok {
		return fmt.Errorf("mock session runner: %q does not exist in session %q: %w",
			rel, pod, ErrWorkspaceFileNotFound)
	}
	delete(w.files, rel)
	return nil
}

// DiscardSessionFiles implements SessionWorkspaceRunner (mock): drop the file
// at path or every file under a directory path. The mock has no baseline to
// restore to, so discarding a change means removing the file — the same end
// state a git workspace reaches for an untracked file, and the only honest
// answer when there is no repository.
func (m *MockSession) DiscardSessionFiles(_ context.Context, ns, pod, path string) error {
	rel, err := cleanWorkspaceRelPath(path, true)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWorkspace(ns, pod)
	if err != nil {
		return err
	}
	prefix := ""
	if rel != workspaceRootRel {
		prefix = rel + "/"
	}
	for file := range w.files {
		if file == rel || strings.HasPrefix(file, prefix) {
			delete(w.files, file)
		}
	}
	return nil
}

// SessionWorkspaceDiff implements SessionWorkspaceRunner (mock): a patch
// describing every file the session holds, since an empty baseline makes each
// of them an addition. It renders nothing but the patch — no coordinates, no
// internal representation — because the API returns it straight to a browser.
// A diff that would cross the bound is refused whole (ErrWorkspaceTooLarge),
// never truncated: a partial patch reads as complete.
func (m *MockSession) SessionWorkspaceDiff(_ context.Context, ns, pod string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, err := m.mockWorkspace(ns, pod)
	if err != nil {
		return "", err
	}
	paths := make([]string, 0, len(w.files))
	for file := range w.files {
		paths = append(paths, file)
	}
	slices.Sort(paths)
	var diff strings.Builder
	for _, file := range paths {
		if err := appendWorkspacePatch(&diff, workspaceNewFilePatch(file, w.files[file])); err != nil {
			return "", fmt.Errorf("mock session runner: %w", err)
		}
	}
	return diff.String(), nil
}

// ---------------------------------------------------------------------------
// K8sSession: the workspace file API over pods/exec
// ---------------------------------------------------------------------------

// workspaceExecFunc is the transport seam of the workspace file API: run one
// argument-array command inside the session pod's container and return its
// bounded stdout. It exists so the argument arrays the runner builds can be
// observed without a cluster; the pod guard still runs in front of it.
type workspaceExecFunc func(ctx context.Context, namespace, pod string, stdin []byte, argv ...string) ([]byte, error)

// workspaceExec is the ONLY way the workspace API reaches into a pod, and it
// refuses to do anything unless three things hold:
//
//  1. the command is a non-empty argument array — never a shell string, so no
//     user data is ever interpolated into a command line;
//  2. the target pod exists, is Running, and carries app=pacwai-session plus a
//     session-id label equal to the pod the coordinates name. That label check
//     is defence in depth for a cluster-wide exec RBAC grant: without it, one
//     typo'd or replayed coordinate would let the control plane run commands in
//     ANY pod the service account can reach;
//  3. the command's output stays inside maxWorkspaceExecOutputBytes.
//
// A command that exits non-zero comes back as a *workspaceExecError carrying
// the exit status and NOTHING of the command's stderr: these errors are logged
// and turned into HTTP statuses, and stderr is where a file's bytes would leak.
func (s *K8sSession) workspaceExec(ctx context.Context, ns, pod string, stdin []byte, argv ...string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("k8s session runner: refusing to exec an empty command")
	}
	if err := s.verifySessionExecTarget(ctx, ns, pod); err != nil {
		return nil, err
	}
	if s.execFn != nil {
		out, err := s.execFn(ctx, ns, pod, stdin, argv...)
		if len(out) > maxWorkspaceExecOutputBytes {
			// The injected transport owes the caller the same bound the real
			// one enforces: a command's output is bounded here, not wherever it
			// happens to come from.
			return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q produced more than %d bytes: %w",
				pod, ns, maxWorkspaceExecOutputBytes, ErrWorkspaceTooLarge)
		}
		return out, err
	}
	// Fail closed: without the REST config there is no way to negotiate the
	// exec upgrade, and guessing at the clientset's base URL would silently use
	// a different credential and host than the one the session was started with.
	if s.restConfig == nil {
		return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q cannot be exec'd without a REST config: %w",
			pod, ns, ErrSessionWorkspaceNotReady)
	}
	return s.spdyExec(ctx, ns, pod, stdin, argv...)
}

// verifySessionExecTarget is the per-exec pod guard (spec: "before every exec").
// Every rejection wraps ErrSessionWorkspaceNotReady, because from the API's
// point of view a pod that is missing, still starting, or not the session it is
// supposed to be is one transient state: the session is not up.
func (s *K8sSession) verifySessionExecTarget(ctx context.Context, ns, pod string) error {
	podObj, err := s.client.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("k8s session runner: session pod %q in namespace %q not found: %w",
				pod, ns, ErrSessionWorkspaceNotReady)
		}
		return fmt.Errorf("k8s session runner: get session pod %q in namespace %q: %w: %w",
			pod, ns, err, ErrSessionWorkspaceNotReady)
	}
	if podObj.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("k8s session runner: session pod %q in namespace %q is not Running (phase %q): %w",
			pod, ns, podObj.Status.Phase, ErrSessionWorkspaceNotReady)
	}
	// The labels are what makes a cluster-wide exec grant safe: they tie this
	// pod to pacwai AND to the session the coordinates name. A pod that lost
	// them (recreated by hand, adopted by another controller) is not a session
	// workspace, however Running it is.
	if podObj.Labels["app"] != sessionAppLabel {
		return fmt.Errorf("k8s session runner: session pod %q in namespace %q is not labelled app=%s: %w",
			pod, ns, sessionAppLabel, ErrSessionWorkspaceNotReady)
	}
	if podObj.Labels[sessionIDLabel] != pod {
		return fmt.Errorf("k8s session runner: session pod %q in namespace %q is labelled session-id=%q, which is not this session: %w",
			pod, ns, podObj.Labels[sessionIDLabel], ErrSessionWorkspaceNotReady)
	}
	return nil
}

// spdyExec is the real transport: a pods/exec subresource request upgraded to
// SPDY, with the command as an argument array and the content (when there is
// any) on stdin. It deliberately asks for stdout only — never a TTY, never the
// pod's stderr — so neither file bytes nor command diagnostics can reach the
// control plane through an error.
//
// The captured stdout is returned even when the command failed: a diff command
// legitimately exits 1 when the files differ, and its patch is exactly the
// output that exit produced.
func (s *K8sSession) spdyExec(ctx context.Context, ns, pod string, stdin []byte, argv ...string) ([]byte, error) {
	request := s.client.CoreV1().RESTClient().Post().
		Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: sessionContainerName,
			Command:   argv,
			Stdin:     len(stdin) > 0,
			Stdout:    true,
			Stderr:    false,
			TTY:       false,
		}, scheme.ParameterCodec).URL()

	executor, err := remotecommand.NewSPDYExecutor(s.restConfig, "POST", request)
	if err != nil {
		return nil, fmt.Errorf("k8s session runner: build exec connection for session pod %q in namespace %q: %w",
			pod, ns, err)
	}
	out := newCappedBuffer(maxWorkspaceExecOutputBytes)
	streamOptions := remotecommand.StreamOptions{Stdout: out}
	if len(stdin) > 0 {
		// A non-nil Stdin makes client-go create a stdin stream. For commands
		// such as `find` and `git diff`, PodExecOptions.Stdin is false; opening
		// that stream anyway leaves the exec waiting instead of returning stdout.
		streamOptions.Stdin = bytes.NewReader(stdin)
	}
	streamErr := executor.StreamWithContext(ctx, streamOptions)
	if out.overflowed {
		return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q produced more than %d bytes: %w",
			pod, ns, maxWorkspaceExecOutputBytes, ErrWorkspaceTooLarge)
	}
	if streamErr != nil {
		return out.Bytes(), s.workspaceExecError(ns, pod, argv, streamErr)
	}
	return out.Bytes(), nil
}

// workspaceExecError wraps a streaming failure without ever quoting the
// command's stderr: the exit status is enough to reason about, and the command
// itself (already validated, no user data interpolated) is enough to log.
func (s *K8sSession) workspaceExecError(ns, pod string, argv []string, err error) error {
	code, ok := workspaceExitStatus(err)
	if !ok {
		return fmt.Errorf("k8s session runner: exec in session pod %q in namespace %q failed: %w", pod, ns, err)
	}
	return &workspaceExecError{pod: pod, namespace: ns, command: argv[0], exitCode: code, err: err}
}

// workspaceExecError is a command that ran and exited non-zero.
type workspaceExecError struct {
	namespace string
	pod       string
	command   string
	exitCode  int
	err       error
}

func (e *workspaceExecError) Error() string {
	return fmt.Sprintf("k8s session runner: %q exited with status %d in session pod %q in namespace %q",
		e.command, e.exitCode, e.pod, e.namespace)
}

// Unwrap keeps errors.Is/errors.As working through the wrapper.
func (e *workspaceExecError) Unwrap() error { return e.err }

// workspaceExitStatus pulls the exit status out of a streaming failure.
func workspaceExitStatus(err error) (int, bool) {
	var exitErr clientexec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus(), true
	}
	return 0, false
}

// cappedBuffer accumulates a command's stdout up to a bound and then keeps
// draining while discarding, so a runaway command cannot stall the stream (and
// cannot grow the control plane's memory). The overflow flag is what turns
// "the file is bigger than the bound" into a typed ErrWorkspaceTooLarge.
type cappedBuffer struct {
	buf        bytes.Buffer
	overflowed bool
	limit      int
}

// newCappedBuffer builds a buffer that keeps at most limit bytes. The limit is
// mandatory: a zero-valued buffer would reject the first byte of any output.
func newCappedBuffer(limit int) *cappedBuffer { return &cappedBuffer{limit: limit} }

// Write never fails and never blocks: bytes past the limit are counted and
// dropped.
func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.overflowed = true
		return len(p), nil
	}
	if len(p) > remaining {
		c.buf.Write(p[:remaining])
		c.overflowed = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }

// resolveWorkspacePath turns a validated workspace-relative path into the
// absolute path inside the pod, resolving symlinks and re-checking containment.
//
// allowMissing covers a write whose target does not exist yet: realpath then
// canonicalises the existing ancestors (so a symlinked directory cannot redirect
// the write) and appends the missing tail literally. The resolved path is then
// required to sit under the workspace mount and outside the protected state —
// that is the check a symlink escape has to survive.
func (s *K8sSession) resolveWorkspacePath(ctx context.Context, ns, pod, rel string, allowMissing bool) (string, error) {
	abs := workspaceAbsPath(rel)
	out, err := s.workspaceResolvePath(ctx, ns, pod, abs, allowMissing)
	if err != nil {
		if !allowMissing && workspaceCommandFailed(err) {
			// A path that cannot be resolved is reported as missing. Whether it
			// is absent or unreadable is deliberately not distinguished: the
			// answer must not become a probe for what exists in the pod.
			return "", fmt.Errorf("k8s session runner: %q does not resolve in session workspace: %w", rel, ErrWorkspaceFileNotFound)
		}
		return "", err
	}
	resolved := strings.TrimRight(string(out), "\n")
	if resolved == "" {
		return "", fmt.Errorf("k8s session runner: %q resolved to an empty path: %w", rel, ErrInvalidWorkspacePath)
	}
	if _, ok := workspaceRelPath(resolved); !ok {
		return "", fmt.Errorf("k8s session runner: %q resolves outside the session workspace or into protected state: %w",
			rel, ErrInvalidWorkspacePath)
	}
	return resolved, nil
}

// workspaceResolvePath canonicalises one absolute path, trying realpath first
// and falling back to readlink -f: BusyBox images (the stub session image is
// Alpine) ship no realpath, and readlink -f canonicalises the same way wherever
// every component but the last exists. A missing tail is only tolerated by
// realpath -m; on an image without it, the parent has to exist.
func (s *K8sSession) workspaceResolvePath(ctx context.Context, ns, pod, abs string, allowMissing bool) ([]byte, error) {
	primary := []string{"realpath", "--", abs}
	if allowMissing {
		primary = []string{"realpath", "-m", "--", abs}
	}
	out, err := s.workspaceExec(ctx, ns, pod, nil, primary...)
	if err == nil {
		return out, nil
	}
	if !workspaceCommandFailed(err) {
		return nil, err
	}
	return s.workspaceExec(ctx, ns, pod, nil, "readlink", "-f", "--", abs)
}

// workspaceCommandFailed reports whether err is "the command ran and exited
// non-zero" rather than a transport failure. Only the former may be read as a
// statement about the workspace.
func workspaceCommandFailed(err error) bool {
	var execErr *workspaceExecError
	return errors.As(err, &execErr)
}

// workspaceGit runs a git command in the session's workspace and returns its
// bounded stdout. Every git invocation goes through here: `git -C <mount>` so
// the command never depends on the container's working directory, an argument
// array so no user data is ever interpolated into a command line, and the pod
// guard in front of it.
func (s *K8sSession) workspaceGit(ctx context.Context, ns, pod string, args ...string) ([]byte, error) {
	argv := make([]string, 0, len(args)+3)
	argv = append(argv, "git", "-C", workspaceMount)
	argv = append(argv, args...)
	return s.workspaceExec(ctx, ns, pod, nil, argv...)
}

// workspaceGitDiff runs a diff command that exits 1 when the files differ —
// diff(1) semantics, which is the point of the command — and returns its
// output. Any other failure is a real failure.
func (s *K8sSession) workspaceGitDiff(ctx context.Context, ns, pod string, args ...string) ([]byte, error) {
	out, err := s.workspaceGit(ctx, ns, pod, args...)
	if err == nil {
		return out, nil
	}
	if code, ok := workspaceExitStatus(err); ok && code == 1 {
		return out, nil
	}
	return nil, err
}

// workspaceFileSize returns a file's size in bytes, trying stat first and
// falling back to wc -c for an image whose stat lacks the format option. Both
// are argument arrays; neither is given a path that could read as a flag,
// because every path here is absolute and inside the workspace mount.
func (s *K8sSession) workspaceFileSize(ctx context.Context, ns, pod, abs string) (int64, error) {
	out, err := s.workspaceExec(ctx, ns, pod, nil, "stat", "-c", "%s", "--", abs)
	if err == nil {
		size, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if parseErr == nil {
			return size, nil
		}
	}
	out, err = s.workspaceExec(ctx, ns, pod, nil, "wc", "-c", "--", abs)
	if err != nil {
		return 0, fmt.Errorf("k8s session runner: cannot size %q in session workspace: %w", abs, ErrWorkspaceFileNotFound)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, fmt.Errorf("k8s session runner: cannot size %q in session workspace: %w", abs, ErrWorkspaceFileNotFound)
	}
	size, parseErr := strconv.ParseInt(fields[0], 10, 64)
	if parseErr != nil {
		return 0, fmt.Errorf("k8s session runner: cannot size %q in session workspace: %w", abs, ErrWorkspaceFileNotFound)
	}
	return size, nil
}

// readWorkspaceFile is the shared read: resolve, size-check, then cat. The
// size check happens first so an oversized file is refused by its stat rather
// than streamed up to the bound; the bound itself still backstops a file that
// grows between the two commands.
func (s *K8sSession) readWorkspaceFile(ctx context.Context, ns, pod, rel string) (WorkspaceFile, error) {
	abs, err := s.resolveWorkspacePath(ctx, ns, pod, rel, false)
	if err != nil {
		return WorkspaceFile{}, err
	}
	size, err := s.workspaceFileSize(ctx, ns, pod, abs)
	if err != nil {
		return WorkspaceFile{}, err
	}
	if size > maxWorkspaceFileBytes {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q is %d bytes, over the %d byte bound: %w",
			rel, size, maxWorkspaceFileBytes, ErrWorkspaceTooLarge)
	}
	out, err := s.workspaceExec(ctx, ns, pod, nil, "cat", "--", abs)
	if err != nil {
		if workspaceCommandFailed(err) {
			return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q could not be read in session workspace: %w",
				rel, ErrWorkspaceFileNotFound)
		}
		return WorkspaceFile{}, err
	}
	if len(out) > maxWorkspaceFileBytes {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q grew past the %d byte bound while reading: %w",
			rel, maxWorkspaceFileBytes, ErrWorkspaceTooLarge)
	}
	if err := validateWorkspaceContent(string(out)); err != nil {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q: %w", rel, err)
	}
	return WorkspaceFile{Path: rel, Content: string(out), Size: int64(len(out))}, nil
}

// ListSessionFiles implements SessionWorkspaceRunner (Kubernetes): one level of
// a directory, as workspace-root-relative entries. Protected state is filtered
// out of the listing — the file API must not surface the IDE's own directories
// even as names — and the result is capped.
func (s *K8sSession) ListSessionFiles(ctx context.Context, ns, pod, path string) ([]WorkspaceEntry, error) {
	rel, err := cleanWorkspaceRelPath(path, true)
	if err != nil {
		return nil, err
	}
	abs, err := s.resolveWorkspacePath(ctx, ns, pod, rel, false)
	if err != nil {
		return nil, err
	}
	entries, err := s.workspaceList(ctx, ns, pod, abs)
	if err != nil {
		if workspaceCommandFailed(err) {
			return nil, fmt.Errorf("k8s session runner: %q could not be listed in session workspace: %w",
				rel, ErrWorkspaceFileNotFound)
		}
		return nil, err
	}
	sortWorkspaceEntries(entries)
	return entries, nil
}

// workspaceList describes one directory level. The whole level is described by
// ONE find: -printf carries the type and the size alongside the path, so a
// 200-entry directory costs one command instead of two hundred. An image whose
// find has no -printf falls back to a stat per entry — correct, but one command
// per entry, which is why it stays a fallback and not the design.
func (s *K8sSession) workspaceList(ctx context.Context, ns, pod, abs string) ([]WorkspaceEntry, error) {
	out, err := s.workspaceExec(ctx, ns, pod, nil,
		"find", abs, "-mindepth", "1", "-maxdepth", "1", "-printf", "%y\t%s\t%p\n")
	if err == nil {
		return parseFindPrintfListing(out), nil
	}
	if !workspaceCommandFailed(err) {
		return nil, err
	}
	out, err = s.workspaceExec(ctx, ns, pod, nil, "find", abs, "-mindepth", "1", "-maxdepth", "1")
	if err != nil {
		return nil, err
	}
	entries := make([]WorkspaceEntry, 0, 16)
	for line := range strings.SplitSeq(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		child, ok := workspaceRelPath(line)
		if !ok {
			// Not under the mount, or protected state: never listed.
			continue
		}
		info, err := s.workspaceStat(ctx, ns, pod, line)
		if err != nil {
			continue
		}
		size := info.size
		if info.dir {
			// Directory sizes are filesystem implementation details (often
			// 4096), not a meaningful file size for the browser.
			size = 0
		}
		entries = append(entries, WorkspaceEntry{Path: child, Dir: info.dir, Size: size})
		if len(entries) >= maxWorkspaceListEntries {
			break
		}
	}
	return entries, nil
}

// parseFindPrintfListing reads "type<TAB>size<TAB>path" records. A record whose
// path is not inside the workspace — or is protected state — is dropped rather
// than listed.
func parseFindPrintfListing(out []byte) []WorkspaceEntry {
	entries := make([]WorkspaceEntry, 0, 16)
	for line := range strings.SplitSeq(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		kind, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		// Everything after the second tab is the path, tabs in a file name
		// included.
		sizeText, path, ok := strings.Cut(rest, "\t")
		if !ok || path == "" {
			continue
		}
		child, ok := workspaceRelPath(path)
		if !ok {
			continue
		}
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil {
			continue
		}
		// find's %y is a single symbolic letter — "d" for a directory — unlike
		// stat's %F, which spells the type out.
		isDir := kind == "d"
		if isDir {
			// %s is the directory's own filesystem size, not file content;
			// keep the same zero-size contract as the mock and stat fallback.
			size = 0
		}
		entries = append(entries, WorkspaceEntry{Path: child, Dir: isDir, Size: size})
		if len(entries) >= maxWorkspaceListEntries {
			break
		}
	}
	return entries
}

// workspaceStatInfo is what one stat call tells the runner about a path.
type workspaceStatInfo struct {
	dir  bool
	size int64
}

// workspaceStat describes one resolved path: directory or not, and its size.
func (s *K8sSession) workspaceStat(ctx context.Context, ns, pod, abs string) (workspaceStatInfo, error) {
	out, err := s.workspaceExec(ctx, ns, pod, nil, "stat", "-c", "%F|%s", "--", abs)
	if err != nil {
		return workspaceStatInfo{}, err
	}
	kind, sizeText, ok := strings.Cut(strings.TrimSpace(string(out)), "|")
	if !ok {
		return workspaceStatInfo{}, fmt.Errorf("k8s session runner: stat output for %q is malformed", abs)
	}
	size, err := strconv.ParseInt(sizeText, 10, 64)
	if err != nil {
		return workspaceStatInfo{}, fmt.Errorf("k8s session runner: stat size for %q is malformed", abs)
	}
	return workspaceStatInfo{dir: strings.HasPrefix(kind, "directory"), size: size}, nil
}

// ReadSessionFile implements SessionWorkspaceRunner (Kubernetes).
func (s *K8sSession) ReadSessionFile(ctx context.Context, ns, pod, path string) (WorkspaceFile, error) {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return WorkspaceFile{}, err
	}
	return s.readWorkspaceFile(ctx, ns, pod, rel)
}

// WriteSessionFile implements SessionWorkspaceRunner (Kubernetes): resolve and
// contain the path, create the parent directories, then push the content in on
// stdin with tee. The content never appears in an argument, so no length or
// quoting rule has to hold for it — only for the path, which is validated.
func (s *K8sSession) WriteSessionFile(ctx context.Context, ns, pod, path, content string) (WorkspaceFile, error) {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return WorkspaceFile{}, err
	}
	if len(content) > maxWorkspaceFileBytes {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q is %d bytes, over the %d byte bound: %w",
			rel, len(content), maxWorkspaceFileBytes, ErrWorkspaceTooLarge)
	}
	if err := validateWorkspaceContent(content); err != nil {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: %q: %w", rel, err)
	}
	abs, err := s.resolveWorkspacePath(ctx, ns, pod, rel, true)
	if err != nil {
		return WorkspaceFile{}, err
	}
	// The parent of a resolved path is always under the mount, but derive it
	// defensively rather than trusting the shape of the string.
	parent := ""
	if idx := strings.LastIndex(abs, "/"); idx > 0 {
		parent = abs[:idx]
	}
	if parent != "" && parent != workspaceMount {
		// mkdir -p on an already-resolved path: every existing ancestor has
		// been through realpath, so a symlink cannot carry the creation out of
		// the workspace.
		if _, err := s.workspaceExec(ctx, ns, pod, nil, "mkdir", "-p", "--", parent); err != nil {
			return WorkspaceFile{}, fmt.Errorf("k8s session runner: cannot create the directory of %q in session workspace: %w",
				rel, err)
		}
	}
	if _, err := s.workspaceExec(ctx, ns, pod, []byte(content), "tee", "--", abs); err != nil {
		return WorkspaceFile{}, fmt.Errorf("k8s session runner: cannot write %q in session workspace: %w", rel, err)
	}
	// tee wrote exactly what it was given; report the file as it now stands.
	return WorkspaceFile{Path: rel, Content: content, Size: int64(len(content))}, nil
}

// DeleteSessionFile implements SessionWorkspaceRunner (Kubernetes). Deleting a
// directory is refused rather than forced: the API deletes files.
//
// A missing file is a 404 here exactly as it is in the mock: the path is
// resolved before anything is removed, and a path that does not resolve cannot
// be deleted. (rm -f alone would not be enough — it succeeds on a path that was
// never there, which would tell the caller their file was deleted.)
func (s *K8sSession) DeleteSessionFile(ctx context.Context, ns, pod, path string) error {
	rel, err := cleanWorkspaceRelPath(path, false)
	if err != nil {
		return err
	}
	abs, err := s.resolveWorkspacePath(ctx, ns, pod, rel, false)
	if err != nil {
		return err
	}
	// readlink -f can canonicalise a missing final component and realpath -m
	// does that too. Check the resolved object explicitly: rm -f would otherwise
	// report success for a file that was never there, and the domain would
	// incorrectly invalidate the owner's reviewed draft.
	info, err := s.workspaceStat(ctx, ns, pod, abs)
	if err != nil {
		if workspaceCommandFailed(err) {
			return fmt.Errorf("k8s session runner: %q does not exist in session workspace: %w",
				rel, ErrWorkspaceFileNotFound)
		}
		return err
	}
	if info.dir {
		return fmt.Errorf("k8s session runner: %q is a directory, not a file: %w",
			rel, ErrWorkspaceFileNotFound)
	}
	// No -f: if the file disappears between stat and rm, the command fails and
	// the caller still gets the same typed 404 rather than a phantom success.
	if _, err := s.workspaceExec(ctx, ns, pod, nil, "rm", "--", abs); err != nil {
		if workspaceCommandFailed(err) {
			return fmt.Errorf("k8s session runner: %q could not be deleted in session workspace: %w",
				rel, ErrWorkspaceFileNotFound)
		}
		return err
	}
	return nil
}

// maxWorkspaceDiffUntrackedFiles bounds how many untracked files one diff will
// render a patch for. Each one costs a command, so without a bound a workspace
// full of tiny new files could turn one diff call into thousands of execs; the
// answer is the same typed refusal as an oversized diff, never a partial patch.
const maxWorkspaceDiffUntrackedFiles = 512

// workspaceGitPathspec renders a validated relative path as a LITERAL git
// pathspec. Git pathspecs are globs by default, so a file whose name contains
// "*" or "?" would otherwise match (and discard) files the caller never asked
// about; :(literal) pins it to the one path.
func workspaceGitPathspec(rel string) string {
	if rel == workspaceRootRel {
		return workspaceRootRel
	}
	return ":(literal)" + rel
}

// workspaceDiscardPathspecs is the pathspec set one discard runs against: the
// requested path, plus an explicit exclude for every piece of protected state.
//
// The excludes are belt-and-braces on top of `git clean` without -x. Ignored
// state already survives a clean, but "ignored" is a property of the repository
// the entrypoint happened to build: if the IDE's or OpenCode's state were ever
// tracked, or the exclude file were missing, a plain `git clean -fd -- .` or a
// `git checkout HEAD -- .` would reach it. Naming the exclusions here makes the
// protection a property of the runner instead of of the image.
func workspaceDiscardPathspecs(rel string) []string {
	specs := []string{workspaceGitPathspec(rel)}
	for _, prefix := range workspaceProtectedPrefixes {
		specs = append(specs, ":(exclude)"+strings.Join(prefix, "/"))
	}
	specs = append(specs, ":(exclude).git")
	return specs
}

// workspaceRepoCheck proves the session workspace has a git baseline to diff or
// discard against. The stub session image has no git at all, and a real image
// whose entrypoint has not finished has no repository yet; both are the same
// typed answer — the workspace is not a repository — because pretending success
// would tell the user their changes were discarded when nothing was touched.
func (s *K8sSession) workspaceRepoCheck(ctx context.Context, ns, pod string) error {
	if _, err := s.workspaceGit(ctx, ns, pod, "rev-parse", "--git-dir"); err != nil {
		return fmt.Errorf("k8s session runner: session workspace %q in namespace %q has no git baseline: %w",
			workspaceMount, ns, ErrWorkspaceNotARepo)
	}
	return nil
}

// DiscardSessionFiles implements SessionWorkspaceRunner (Kubernetes): throw
// away every change below path, in the order that cannot lose work:
//
//  1. reset the index for the path, so anything staged is unstaged first;
//  2. restore the tracked files from HEAD, so the worktree matches the baseline;
//  3. git clean -fd — WITHOUT -x — to remove the files the session created.
//
// Every step runs against workspaceDiscardPathspecs: the requested path plus an
// exclude for each piece of protected state, so no step can reach the IDE's or
// OpenCode's own files even if the repository stopped ignoring them. Step 3's
// missing -x is the second half of the same protection.
//
// A path git has never seen has nothing to unstage or restore (that is the
// normal case for a file the session just created), so steps 1 and 2 tolerate a
// command that exits non-zero; a transport failure is still an error, and step 3
// must succeed for the call to report success.
//
// A session whose pod carries the multi-repo manifest takes the per-repo path
// instead (session_workspace_repos.go): the same sequence scoped to the
// longest-prefix managed repo, root aggregation over every managed repo, and
// the typed ErrWorkspaceUnmanagedRepo refusal around orphan repo directories.
func (s *K8sSession) DiscardSessionFiles(ctx context.Context, ns, pod, path string) error {
	rel, err := cleanWorkspaceRelPath(path, true)
	if err != nil {
		return err
	}
	// A session started with repo links discards per managed repo (longest
	// prefix), aggregates the roots for ".", and refuses around unmanaged repo
	// directories; a repo-less session keeps the historical single-repo flow
	// below, command for command (session_workspace_repos.go).
	repos, err := s.workspaceReposManifest(ctx, ns, pod)
	if err != nil {
		return err
	}
	if len(repos) > 0 {
		return s.discardSessionFilesMultiRepo(ctx, ns, pod, rel, repos)
	}
	if err := s.workspaceRepoCheck(ctx, ns, pod); err != nil {
		return err
	}
	pathspecs := workspaceDiscardPathspecs(rel)
	for _, step := range [][]string{
		{"reset", "-q", "--"},
		{"checkout", "HEAD", "--"},
	} {
		argv := append(append([]string{}, step...), pathspecs...)
		if _, err := s.workspaceGit(ctx, ns, pod, argv...); err != nil {
			if workspaceCommandFailed(err) {
				// Nothing for this step to do below the path: a brand-new file
				// is in neither the index nor HEAD. git clean removes it.
				continue
			}
			return fmt.Errorf("k8s session runner: cannot discard %q in session workspace: %w", rel, err)
		}
	}
	// No -x: ignored state (the IDE's, OpenCode's, the agent's temp dir) is
	// deliberately left alone, on top of the excludes above.
	clean := append([]string{"clean", "-fd", "--"}, pathspecs...)
	if _, err := s.workspaceGit(ctx, ns, pod, clean...); err != nil {
		return fmt.Errorf("k8s session runner: cannot discard %q in session workspace: %w", rel, err)
	}
	return nil
}

// workspaceDiffExcludes are the pathspecs that keep protected state out of a
// diff even if it somehow became tracked. They mirror
// workspaceProtectedPrefixes, so the runner and the session image cannot drift
// into disagreeing about what the workspace's own state is.
func workspaceDiffExcludes() []string {
	excludes := make([]string, 0, len(workspaceProtectedPrefixes)+2)
	excludes = append(excludes, workspaceRootRel)
	for _, prefix := range workspaceProtectedPrefixes {
		excludes = append(excludes, ":(exclude)"+strings.Join(prefix, "/"))
	}
	excludes = append(excludes, ":(exclude).git")
	return excludes
}

// SessionWorkspaceDiff implements SessionWorkspaceRunner (Kubernetes): a
// unified patch of the workspace against its baseline, covering tracked changes
// AND untracked files, and excluding protected state.
//
// Tracked state comes from `git diff HEAD` in one command. Untracked files are
// listed with `git ls-files --others --exclude-standard -z` and rendered with
// `git diff --no-index` per file: that is deliberately NOT `git add -N`
// (intent-to-add), which would mutate the user's index just so a read-only
// endpoint could see their new files.
//
// `--no-ext-diff --no-textconv` matter: without them a .gitattributes in the
// workspace could make git run an external program or expand a text conversion
// over the whole diff. Every argument is a literal array element; no user data
// is ever interpolated into a command line.
//
// A session whose pod carries the multi-repo manifest renders one diff for the
// whole workspace instead (session_workspace_repos.go): every managed repo's
// tracked changes with workspace-relative patch headers, every repo's
// untracked files, and the non-repo files at the workspace root.
func (s *K8sSession) SessionWorkspaceDiff(ctx context.Context, ns, pod string) (string, error) {
	repos, err := s.workspaceReposManifest(ctx, ns, pod)
	if err != nil {
		return "", err
	}
	if len(repos) > 0 {
		return s.sessionWorkspaceDiffMultiRepo(ctx, ns, pod, repos)
	}
	if err := s.workspaceRepoCheck(ctx, ns, pod); err != nil {
		return "", err
	}
	var diff strings.Builder

	tracked, err := s.workspaceGitDiff(ctx, ns, pod, append([]string{
		"diff", "--no-color", "--no-ext-diff", "--no-textconv", "HEAD", "--",
	}, workspaceDiffExcludes()...)...)
	if err != nil {
		return "", fmt.Errorf("k8s session runner: cannot diff the session workspace: %w", err)
	}
	if len(tracked) > 0 {
		if err := appendWorkspacePatch(&diff, string(tracked)); err != nil {
			return "", err
		}
	}

	untracked, err := s.workspaceUntrackedFiles(ctx, ns, pod)
	if err != nil {
		return "", err
	}
	for _, rel := range untracked {
		// The path is relative to the repository root, which is also the
		// command's directory, so the patch's a/ and b/ names line up with the
		// tracked half and with what the mock renders.
		//
		// No "--" separator here: git diff --no-index takes two path operands
		// rather than pathspecs, and neither operand can be mistaken for an
		// option — /dev/null is absolute, and rel was validated to be relative
		// and to not start with "-". (--no-index also means the operand is a
		// literal path, so a file named "a*b.txt" is not glob-matched.)
		patch, err := s.workspaceGitDiff(ctx, ns, pod, "diff", "--no-index", "--no-color",
			"--no-ext-diff", "--no-textconv", "/dev/null", rel)
		if err != nil {
			return "", fmt.Errorf("k8s session runner: cannot diff the untracked file %q: %w", rel, err)
		}
		if len(patch) == 0 {
			continue
		}
		if err := appendWorkspacePatch(&diff, string(patch)); err != nil {
			return "", err
		}
	}
	return diff.String(), nil
}

// workspaceUntrackedFiles lists the files the session created that git does not
// know about, excluding the ones the image git-excludes and the protected state
// the runner refuses to touch. NUL-separated output is parsed rather than
// newline-split: file names may contain newlines.
func (s *K8sSession) workspaceUntrackedFiles(ctx context.Context, ns, pod string) ([]string, error) {
	out, err := s.workspaceGit(ctx, ns, pod, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("k8s session runner: cannot list the session workspace's untracked files: %w", err)
	}
	paths := make([]string, 0, 16)
	for entry := range bytes.SplitSeq(bytes.TrimRight(out, "\x00"), []byte{'\x00'}) {
		// No trimming: a file name may legitimately begin or end with a space,
		// and the NUL framing already gives the exact name.
		rel := string(entry)
		if rel == "" || rel == workspaceRootRel {
			continue
		}
		// The authoritative filter: whatever the image's exclude file says, the
		// runner never renders or touches protected state.
		if workspacePathIsProtectedString(rel) {
			continue
		}
		if _, err := cleanWorkspaceRelPath(rel, false); err != nil {
			// Not a path this API could ever have produced or accept.
			continue
		}
		paths = append(paths, rel)
		if len(paths) >= maxWorkspaceDiffUntrackedFiles {
			return nil, fmt.Errorf("k8s session runner: the session workspace has more than %d untracked files: %w",
				maxWorkspaceDiffUntrackedFiles, ErrWorkspaceTooLarge)
		}
	}
	slices.Sort(paths)
	return paths, nil
}
