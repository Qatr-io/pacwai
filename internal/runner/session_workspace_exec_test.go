package runner

// S11b command-construction tests for the Kubernetes half of the session
// workspace API.
//
// These pin what the runner SENDS INTO THE POD, not what a cluster does with
// it: the argument arrays (never a shell string, never user data interpolated
// into a command), the order of the discard steps, the pathspecs that keep
// protected state out of them, and the output bound. The transport is swapped
// for an execFn that records every call, and the pod is a fake clientset object
// carrying the labels the per-exec guard requires — so the guard itself is
// exercised too, without a cluster.
//
// The mock's half of the contract lives in session_workspace_test.go.

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

const sessionExecTestNamespace = "pacwai-acme"

// sessionExecTestPod is a Running session pod carrying the identity labels the
// per-exec guard checks.
func sessionExecTestPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: sessionExecTestNamespace,
			Labels: map[string]string{
				"app":          sessionAppLabel,
				sessionIDLabel: name,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func TestParseFindPrintfListingUsesZeroForDirectories(t *testing.T) {
	entries := parseFindPrintfListing([]byte("d\t4096\t/workspace/notes\nf\t12\t/workspace/notes/hello.txt\n"))
	if len(entries) != 2 {
		t.Fatalf("parseFindPrintfListing returned %d entries, want 2: %+v", len(entries), entries)
	}
	if !entries[0].Dir || entries[0].Size != 0 {
		t.Errorf("directory entry = %+v, want Dir=true and Size=0", entries[0])
	}
	if entries[1].Dir || entries[1].Size != 12 {
		t.Errorf("file entry = %+v, want Dir=false and Size=12", entries[1])
	}
}

// execCall is one command the runner asked the pod to run.
type execCall struct {
	argv  []string
	stdin []byte
}

// scriptedExec records every command and answers from a script the test sets.
type scriptedExec struct {
	mu       sync.Mutex
	calls    []execCall
	response func(argv []string, stdin []byte) ([]byte, error)
}

func (e *scriptedExec) run(_ context.Context, _, _ string, stdin []byte, argv ...string) ([]byte, error) {
	e.mu.Lock()
	e.calls = append(e.calls, execCall{argv: slices.Clone(argv), stdin: slices.Clone(stdin)})
	e.mu.Unlock()
	if e.response == nil {
		return nil, nil
	}
	return e.response(argv, stdin)
}

// argvs returns the commands in the order they were issued.
func (e *scriptedExec) argvs() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]string, len(e.calls))
	for i := range e.calls {
		out[i] = e.calls[i].argv
	}
	return out
}

// newScriptedSession builds a K8sSession whose transport is the recorder and
// whose pod is a fake object with the guard's labels.
func newScriptedSession(t *testing.T, pods ...*corev1.Pod) (*K8sSession, *scriptedExec) {
	t.Helper()
	objects := make([]runtime.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	ex := &scriptedExec{}
	s := NewK8sSessionWithConfig(fake.NewSimpleClientset(objects...), &rest.Config{}, sessionTestCfg())
	s.execFn = ex.run
	return s, ex
}

// commandFailed builds the error the runner produces for a command that ran and
// exited non-zero — the shape workspaceCommandFailed and the diff's exit-1
// tolerance both key off.
func commandFailed(command string, code int) error {
	return &workspaceExecError{command: command, exitCode: code, err: errors.New("exit")}
}

// TestCappedBufferKeepsItsBound pins what a bounded buffer does: it keeps the
// prefix up to its limit, flags the overflow, and never fails or blocks the
// writer while draining the rest.
func TestCappedBufferKeepsItsBound(t *testing.T) {
	small := newCappedBuffer(4)
	if _, err := small.Write([]byte("ab")); err != nil {
		t.Fatalf("Write = %v, want nil", err)
	}
	if got := string(small.Bytes()); got != "ab" {
		t.Errorf("Bytes() = %q, want %q", got, "ab")
	}
	if small.overflowed {
		t.Error("overflowed = true after 2 of 4 bytes, want false")
	}

	// A write that straddles the limit keeps the prefix and flags the overflow.
	if _, err := small.Write([]byte("cdef")); err != nil {
		t.Fatalf("Write = %v, want nil", err)
	}
	if got := string(small.Bytes()); got != "abcd" {
		t.Errorf("Bytes() = %q, want %q", got, "abcd")
	}
	if !small.overflowed {
		t.Error("overflowed = false after exceeding the limit, want true")
	}

	// Draining past the limit must keep consuming (never block, never grow) and
	// must never fail the writer.
	if n, err := small.Write(bytes.Repeat([]byte("x"), 1<<20)); err != nil || n != 1<<20 {
		t.Errorf("Write = (%d, %v), want the full length and no error", n, err)
	}
	if got := len(small.Bytes()); got != 4 {
		t.Errorf("len(Bytes()) = %d after a 1MiB write, want the 4 byte limit", got)
	}

	// The bound the runner actually uses is the package constant, not a literal.
	runner := newCappedBuffer(maxWorkspaceExecOutputBytes)
	if _, err := runner.Write(bytes.Repeat([]byte("a"), maxWorkspaceExecOutputBytes)); err != nil {
		t.Fatalf("Write = %v, want nil", err)
	}
	if runner.overflowed {
		t.Error("overflowed = true at exactly the limit, want false")
	}
	if _, err := runner.Write([]byte("one more")); err != nil {
		t.Fatalf("Write = %v, want nil", err)
	}
	if !runner.overflowed {
		t.Error("overflowed = false one byte past the limit, want true")
	}
}

// TestCappedBufferIsAlwaysBuiltWithALimit is the guard for the merge blocker
// this package already shipped once: `var out cappedBuffer` has no limit, and a
// buffer with no limit marks the FIRST byte of any output as overflow — every
// read, listing and diff would fail. The behavioural test above cannot catch
// that, because the fault was not in cappedBuffer but in the declaration that
// skipped its constructor, and a zero value compiles just as happily.
//
// So the source is checked directly: every cappedBuffer in the package must be
// built by a literal that names a limit. A future `var out cappedBuffer`, or an
// `&cappedBuffer{}`, fails here rather than in a cluster.
func TestCappedBufferIsAlwaysBuiltWithALimit(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "session_workspace.go", nil, parser.AllErrors)
	if err != nil {
		t.Fatalf("parsing session_workspace.go: %v", err)
	}

	isCappedBuffer := func(expr ast.Expr) bool {
		stars := 0
		for {
			star, ok := expr.(*ast.StarExpr)
			if !ok {
				break
			}
			stars++
			expr = star.X
		}
		id, ok := expr.(*ast.Ident)
		return ok && id.Name == "cappedBuffer" && stars <= 1
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ValueSpec:
			// var out cappedBuffer — the shape that caused the outage.
			if node.Type != nil && isCappedBuffer(node.Type) {
				t.Errorf("%s: cappedBuffer declared without a limit; build one with newCappedBuffer(maxWorkspaceExecOutputBytes)",
					fset.Position(node.Pos()))
			}
		case *ast.CompositeLit:
			lit, ok := node.Type.(*ast.Ident)
			if !ok || lit.Name != "cappedBuffer" {
				return true
			}
			var namesLimit bool
			for _, field := range node.Elts {
				kv, ok := field.(*ast.KeyValueExpr)
				if ok {
					if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "limit" {
						namesLimit = true
					}
				}
			}
			if !namesLimit {
				t.Errorf("%s: &cappedBuffer{...} without a limit field; use newCappedBuffer(...)",
					fset.Position(node.Pos()))
			}
		}
		return true
	})
}

// TestSessionWorkspaceK8sExecGuard pins the per-exec identity check: nothing is
// run in a pod that is missing, not Running, or not the session it claims to be.
func TestSessionWorkspaceK8sExecGuard(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-guard"

	notRunning := sessionExecTestPod(pod)
	notRunning.Status.Phase = corev1.PodPending

	wrongApp := sessionExecTestPod(pod)
	wrongApp.Labels["app"] = "something-else"

	wrongSession := sessionExecTestPod(pod)
	wrongSession.Labels[sessionIDLabel] = "ses-somebody-else"

	cases := []struct {
		name string
		pods []*corev1.Pod
	}{
		{"missing pod", nil},
		{"pod not running", []*corev1.Pod{notRunning}},
		{"pod without the app label", []*corev1.Pod{wrongApp}},
		{"pod of another session", []*corev1.Pod{wrongSession}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, ex := newScriptedSession(t, tc.pods...)
			_, err := s.ListSessionFiles(ctx, sessionExecTestNamespace, pod, ".")
			if !errors.Is(err, ErrSessionWorkspaceNotReady) {
				t.Errorf("ListSessionFiles error = %v, want errors.Is ErrSessionWorkspaceNotReady", err)
			}
			if len(ex.argvs()) != 0 {
				t.Errorf("ran %d commands against a pod that is not this session, want 0", len(ex.argvs()))
			}
		})
	}
}

// TestSessionWorkspaceK8sReadResolvesAndContainsPath pins the two things a read
// must do before it touches a byte: resolve the path with realpath (so a symlink
// cannot point outside the workspace) and re-check containment.
func TestSessionWorkspaceK8sReadResolvesAndContainsPath(t *testing.T) {
	ctx := context.Background()
	const (
		pod = "ses-read"
		rel = "notes/hello.txt"
		abs = "/workspace/notes/hello.txt"
	)

	t.Run("resolved path is used by every later command", func(t *testing.T) {
		s, ex := newScriptedSession(t, sessionExecTestPod(pod))
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			switch argv[0] {
			case "realpath":
				return []byte(abs + "\n"), nil
			case "stat":
				return []byte("5\n"), nil
			case "cat":
				return []byte("hello"), nil
			}
			t.Fatalf("unexpected command %q", argv)
			return nil, nil
		}

		got, err := s.ReadSessionFile(ctx, sessionExecTestNamespace, pod, rel)
		if err != nil {
			t.Fatalf("ReadSessionFile = %v, want nil", err)
		}
		if got.Path != rel || got.Content != "hello" || got.Size != 5 {
			t.Errorf("ReadSessionFile = %+v, want the file at %q", got, rel)
		}
		for _, argv := range ex.argvs() {
			if !slices.Contains(argv, abs) {
				t.Errorf("command %q never used the resolved path %q", argv, abs)
			}
		}
	})

	t.Run("symlink escape is refused before anything is read", func(t *testing.T) {
		s, ex := newScriptedSession(t, sessionExecTestPod(pod))
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			if argv[0] == "realpath" {
				// The workspace holds a symlink pointing outside the mount.
				return []byte("/etc/passwd\n"), nil
			}
			t.Fatalf("command %q ran against a path that escaped the workspace", argv)
			return nil, nil
		}

		_, err := s.ReadSessionFile(ctx, sessionExecTestNamespace, pod, "link/passwd")
		if !errors.Is(err, ErrInvalidWorkspacePath) {
			t.Errorf("ReadSessionFile error = %v, want errors.Is ErrInvalidWorkspacePath", err)
		}
		if len(ex.argvs()) != 1 {
			t.Errorf("ran %d commands, want only the resolution", len(ex.argvs()))
		}
	})

	t.Run("protected state is refused even when it resolves inside the mount", func(t *testing.T) {
		s, ex := newScriptedSession(t, sessionExecTestPod(pod))
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			if argv[0] == "realpath" {
				return []byte("/workspace/.openvscode-server/data/db\n"), nil
			}
			t.Fatalf("command %q ran against protected state", argv)
			return nil, nil
		}

		_, err := s.ReadSessionFile(ctx, sessionExecTestNamespace, pod, "link/db")
		if !errors.Is(err, ErrInvalidWorkspacePath) {
			t.Errorf("ReadSessionFile error = %v, want errors.Is ErrInvalidWorkspacePath", err)
		}
	})

	t.Run("missing file is a 404, not a transport error", func(t *testing.T) {
		s, ex := newScriptedSession(t, sessionExecTestPod(pod))
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			return nil, commandFailed(argv[0], 1)
		}

		_, err := s.ReadSessionFile(ctx, sessionExecTestNamespace, pod, "notes/gone.txt")
		if !errors.Is(err, ErrWorkspaceFileNotFound) {
			t.Errorf("ReadSessionFile error = %v, want errors.Is ErrWorkspaceFileNotFound", err)
		}
	})

	t.Run("a realpath-less image falls back to readlink", func(t *testing.T) {
		s, ex := newScriptedSession(t, sessionExecTestPod(pod))
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			switch argv[0] {
			case "realpath":
				return nil, commandFailed("realpath", 127)
			case "readlink":
				return []byte(abs + "\n"), nil
			case "stat":
				return []byte("5\n"), nil
			case "cat":
				return []byte("hello"), nil
			}
			t.Fatalf("unexpected command %q", argv)
			return nil, nil
		}

		if _, err := s.ReadSessionFile(ctx, sessionExecTestNamespace, pod, rel); err != nil {
			t.Fatalf("ReadSessionFile = %v, want nil", err)
		}
		var usedReadlink bool
		for _, argv := range ex.argvs() {
			if argv[0] == "readlink" {
				usedReadlink = true
			}
		}
		if !usedReadlink {
			t.Error("no readlink fallback was issued although realpath is unavailable")
		}
	})
}

// TestSessionWorkspaceK8sDeleteMissingFileIsNotFound pins the mock's 404
// semantics on the Kubernetes side: rm -f alone would succeed on a path that was
// never there.
func TestSessionWorkspaceK8sDeleteMissingFileIsNotFound(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-delete"

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch argv[0] {
		case "realpath":
			return nil, commandFailed(argv[0], 1)
		case "readlink":
			// GNU readlink -f accepts a missing final component. This is the
			// case that made rm -f return a phantom successful delete.
			return []byte("/workspace/notes/gone.txt\n"), nil
		case "stat":
			return nil, commandFailed(argv[0], 1)
		case "rm":
			// A broken implementation reaches here and returns success.
			return []byte{}, nil
		default:
			t.Fatalf("unexpected command %q", argv)
			return nil, nil
		}
	}

	if err := s.DeleteSessionFile(ctx, sessionExecTestNamespace, pod, "notes/gone.txt"); !errors.Is(err, ErrWorkspaceFileNotFound) {
		t.Errorf("DeleteSessionFile error = %v, want errors.Is ErrWorkspaceFileNotFound", err)
	}
	// The path is resolved and refused; nothing is removed.
	for _, argv := range ex.argvs() {
		if argv[0] == "rm" {
			t.Errorf("ran %q against a file that does not exist", argv)
		}
	}
	if len(ex.argvs()) == 0 {
		t.Error("no command ran, so the 404 came from somewhere other than the pod")
	}
}

// TestSessionWorkspaceK8sDiffIncludesUntrackedFiles pins the diff contract:
// tracked changes from git diff HEAD, untracked files from ls-files plus
// git diff --no-index, and never an index mutation.
func TestSessionWorkspaceK8sDiffIncludesUntrackedFiles(t *testing.T) {
	ctx := context.Background()
	const (
		pod       = "ses-diff"
		untracked = "notes/new-file.txt"
	)

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "rev-parse"):
			return []byte(".git\n"), nil
		case strings.Contains(joined, "diff --no-index"):
			return []byte("diff --git a/dev/null b/" + untracked + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + untracked + "\n@@ -0,0 +1,1 @@\n+hello\n"), nil
		case strings.Contains(joined, "ls-files"):
			return []byte(untracked + "\x00"), nil
		case strings.Contains(joined, "diff"):
			return []byte("diff --git a/tracked.txt b/tracked.txt\n--- a/tracked.txt\n+++ b/tracked.txt\n@@ -1 +1 @@\n-old\n+new\n"), nil
		}
		t.Fatalf("unexpected command %q", argv)
		return nil, nil
	}

	diff, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod)
	if err != nil {
		t.Fatalf("SessionWorkspaceDiff = %v, want nil", err)
	}
	for _, want := range []string{"notes/new-file.txt", "tracked.txt", "@@ -0,0 +1,1 @@"} {
		if !strings.Contains(diff, want) {
			t.Errorf("SessionWorkspaceDiff = %q, want it to mention %q", diff, want)
		}
	}

	var sawNoIndex, sawLsFiles bool
	for _, argv := range ex.argvs() {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "diff --no-index") {
			sawNoIndex = true
			if !slices.Contains(argv, untracked) {
				t.Errorf("git diff --no-index ran without the untracked path: %q", argv)
			}
		}
		if strings.Contains(joined, "ls-files") {
			sawLsFiles = true
			if !slices.Contains(argv, "--exclude-standard") {
				t.Errorf("git ls-files ran without --exclude-standard: %q", argv)
			}
		}
		// Reading a diff must never touch the user's index.
		if slices.Contains(argv, "add") {
			t.Errorf("diff mutated the index with %q", argv)
		}
	}
	if !sawNoIndex || !sawLsFiles {
		t.Errorf("diff ran neither git diff --no-index nor git ls-files (calls: %v)", ex.argvs())
	}
}

// TestSessionWorkspaceK8sDiffOversizeIsTyped pins "never a partial patch": a
// diff past the bound is refused, not truncated.
func TestSessionWorkspaceK8sDiffOversizeIsTyped(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-diff-big"

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	huge := strings.Repeat("x", maxWorkspaceDiffBytes+1)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "rev-parse"):
			return []byte(".git\n"), nil
		case strings.Contains(joined, "ls-files"):
			return nil, nil
		default:
			return []byte(huge), nil
		}
	}

	if _, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod); !errors.Is(err, ErrWorkspaceTooLarge) {
		t.Errorf("SessionWorkspaceDiff error = %v, want errors.Is ErrWorkspaceTooLarge", err)
	}
}

// TestSessionWorkspaceK8sDiscardOrderingAndExcludes pins the discard sequence:
// reset, then checkout from HEAD, then clean without -x — every step against the
// requested path plus explicit excludes for the protected state.
func TestSessionWorkspaceK8sDiscardOrderingAndExcludes(t *testing.T) {
	ctx := context.Background()
	const (
		pod = "ses-discard"
		rel = "notes/discard-me.txt"
	)

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, rel); err != nil {
		t.Fatalf("DiscardSessionFiles = %v, want nil", err)
	}

	calls := ex.argvs()
	if len(calls) != 4 {
		t.Fatalf("ran %d commands (%v), want the repository check plus three discard steps", len(calls), calls)
	}
	if got := strings.Join(calls[0], " "); !strings.Contains(got, "rev-parse") {
		t.Errorf("first command = %q, want the repository check", got)
	}

	steps := []struct {
		index int
		want  string
	}{
		{1, "reset"},
		{2, "checkout"},
		{3, "clean"},
	}
	// Every step is scoped to the one path the caller named, as a LITERAL
	// pathspec: a bare rel would be a glob to git.
	spec := ":(literal)" + rel
	for _, step := range steps {
		argv := calls[step.index]
		if !slices.Contains(argv, step.want) {
			t.Errorf("command %d = %q, want it to run git %s", step.index, argv, step.want)
		}
		if !slices.Contains(argv, spec) {
			t.Errorf("command %d = %q, want it scoped to the literal pathspec %q", step.index, argv, spec)
		}
		for _, protected := range []string{".config/opencode", ".cache/Microsoft", ".openvscode-server", ".tmp", ".git"} {
			if !slices.Contains(argv, ":(exclude)"+protected) {
				t.Errorf("command %d = %q, want an exclude for %q", step.index, argv, protected)
			}
		}
	}

	// clean must not carry -x: that is what would delete the ignored IDE and
	// OpenCode state.
	clean := calls[3]
	if slices.Contains(clean, "-x") {
		t.Errorf("git clean ran with -x: %q", clean)
	}
	if !slices.Contains(clean, "-fd") {
		t.Errorf("git clean ran without -fd: %q", clean)
	}

	// The literal pathspec keeps a "*" in a file name from matching other files.
	if !slices.Contains(calls[1], spec) {
		t.Errorf("reset ran without the literal pathspec: %q", calls[1])
	}
}

// TestSessionWorkspaceK8sDiscardRootProtectsState is the root case: discarding
// everything must still exclude the protected state from every step.
func TestSessionWorkspaceK8sDiscardRootProtectsState(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-discard-root"

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, "."); err != nil {
		t.Fatalf("DiscardSessionFiles = %v, want nil", err)
	}
	calls := ex.argvs()
	if len(calls) != 4 {
		t.Fatalf("ran %d commands, want the repository check plus three discard steps", len(calls))
	}
	for _, argv := range calls[1:] {
		if !slices.Contains(argv, ".") {
			t.Errorf("command %q is not scoped to the workspace root", argv)
		}
		if !slices.Contains(argv, ":(exclude).openvscode-server-data") {
			t.Errorf("command %q does not exclude the IDE's data directory", argv)
		}
	}
}

// TestSessionWorkspaceK8sDiscardWithoutRepoIsTyped pins the stub-image answer:
// no git baseline is a typed 409, never a pretend success.
func TestSessionWorkspaceK8sDiscardWithoutRepoIsTyped(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-nogit"

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	// git is simply not installed: every command fails with 127.
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		return nil, commandFailed(argv[0], 127)
	}

	if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, "."); !errors.Is(err, ErrWorkspaceNotARepo) {
		t.Errorf("DiscardSessionFiles error = %v, want errors.Is ErrWorkspaceNotARepo", err)
	}
	if _, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod); !errors.Is(err, ErrWorkspaceNotARepo) {
		t.Errorf("SessionWorkspaceDiff error = %v, want errors.Is ErrWorkspaceNotARepo", err)
	}
	// Two repository checks and nothing else: a workspace with no baseline is
	// never half-discarded and never diffed.
	if got := len(ex.argvs()); got != 2 {
		t.Errorf("ran %d commands (%v), want only the two repository checks", got, ex.argvs())
	}
}

// TestSessionWorkspaceK8sExecOutputIsBounded pins the 1MiB ceiling on the
// transport: an injected execFn is held to the same bound the SPDY stream
// enforces, so no command can grow the control plane's memory.
//
// The bound is asserted at workspaceExec rather than through ReadSessionFile
// because a read has a second, smaller bound (maxWorkspaceFileBytes) that a
// 1MiB payload trips first — testing the read would then prove the wrong thing.
func TestSessionWorkspaceK8sExecOutputIsBounded(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-bound"

	s, _ := newScriptedSession(t, sessionExecTestPod(pod))
	s.execFn = func(_ context.Context, _, _ string, _ []byte, _ ...string) ([]byte, error) {
		return bytes.Repeat([]byte("x"), maxWorkspaceExecOutputBytes+1), nil
	}
	if _, err := s.workspaceExec(ctx, sessionExecTestNamespace, pod, nil, "cat", "--", "/workspace/big.txt"); !errors.Is(err, ErrWorkspaceTooLarge) {
		t.Errorf("workspaceExec one byte over the bound = %v, want errors.Is ErrWorkspaceTooLarge", err)
	}

	// At exactly the bound the output is allowed through unchanged.
	s.execFn = func(_ context.Context, _, _ string, _ []byte, _ ...string) ([]byte, error) {
		return bytes.Repeat([]byte("x"), maxWorkspaceExecOutputBytes), nil
	}
	out, err := s.workspaceExec(ctx, sessionExecTestNamespace, pod, nil, "cat", "--", "/workspace/big.txt")
	if err != nil {
		t.Errorf("workspaceExec at the bound = %v, want nil", err)
	}
	if len(out) != maxWorkspaceExecOutputBytes {
		t.Errorf("workspaceExec returned %d bytes at the bound, want all %d", len(out), maxWorkspaceExecOutputBytes)
	}
}

// TestSessionWorkspaceK8sWriteUsesStdin pins that content travels on stdin and
// never appears in an argument.
func TestSessionWorkspaceK8sWriteUsesStdin(t *testing.T) {
	ctx := context.Background()
	const (
		pod     = "ses-write"
		rel     = "notes/written.txt"
		content = "the quick brown fox\n"
	)

	s, ex := newScriptedSession(t, sessionExecTestPod(pod))
	abs := "/workspace/" + rel
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch argv[0] {
		case "realpath":
			return []byte(abs + "\n"), nil
		case "mkdir", "tee":
			return nil, nil
		}
		t.Fatalf("unexpected command %q", argv)
		return nil, nil
	}
	got, err := s.WriteSessionFile(ctx, sessionExecTestNamespace, pod, rel, content)
	if err != nil {
		t.Fatalf("WriteSessionFile = %v, want nil", err)
	}
	if got.Path != rel || got.Content != content || got.Size != int64(len(content)) {
		t.Errorf("WriteSessionFile = %+v, want the file just written at %q", got, rel)
	}

	var wrote bool
	for _, call := range func() []execCall {
		ex.mu.Lock()
		defer ex.mu.Unlock()
		return slices.Clone(ex.calls)
	}() {
		for _, arg := range call.argv {
			if strings.Contains(arg, content) || strings.Contains(arg, "fox") {
				t.Errorf("command %q interpolated file content into an argument", call.argv)
			}
		}
		if slices.Contains(call.argv, "tee") {
			wrote = true
			if string(call.stdin) != content {
				t.Errorf("tee stdin = %q, want the file content", call.stdin)
			}
		}
	}
	if !wrote {
		t.Errorf("no tee command ran (calls: %v)", ex.argvs())
	}
}
