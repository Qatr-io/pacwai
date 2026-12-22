package runner

// Focused regression tests for two multi-repo workspace review findings.
// Both drive the Kubernetes half through the scriptedExec/fake-clientset
// harness (session_workspace_exec_test.go, session_workspace_repos_test.go),
// so the command sequences are pinned without a cluster:
//
//  1. TestSessionWorkspaceK8sMultiRepoDiffSurvivesUnbornHeadRepo — a managed
//     repo whose HEAD is unborn (a clone with no commit yet) must not fail
//     SessionWorkspaceDiff for the whole workspace: that repo's tracked diff
//     is empty, its untracked files still render, and the other repos' diffs
//     and the loose root files are untouched. Discovering the unborn state
//     with a rev-parse HEAD probe is an allowed route; swallowing a transport
//     failure is not.
//  2. TestSessionWorkspaceK8sRootDiscardEnforcesLooseFileBoundUpFront — the
//     root discard's loose-file phase must enumerate and count the non-repo
//     files and enforce maxWorkspaceDiffUntrackedFiles BEFORE any destructive
//     command: an over-bound workspace is refused with ErrWorkspaceTooLarge
//     without partial deletion (no rm, and no reset/checkout/clean either).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	clientexec "k8s.io/client-go/util/exec"
)

// gitFatalFailure builds the failure the real transport reports for a git
// command that ran and exited with git's fatal status — the shape spdyExec
// produces: a *workspaceExecError (which workspaceCommandFailed matches)
// whose wrapped error carries the exit status (which workspaceExitStatus
// reads). Exit 128 is git's fatal code: `git diff HEAD` against an unborn
// HEAD is a fatal revision error, not diff's exit-1 "the files differ".
func gitFatalFailure(command string, code int) error {
	return &workspaceExecError{
		command:  command,
		exitCode: code,
		err:      clientexec.CodeExitError{Err: fmt.Errorf("exit status %d", code), Code: code},
	}
}

// unbornRepoDiffScript is the deterministic scripted exec for the multi-repo
// diff with managed repo B unborn (repo A healthy): it answers exactly the
// commands the diff flow may issue — the per-repo tracked diff, the per-repo
// ls-files, the per-file git diff --no-index, the root loose listing, and a
// rev-parse HEAD probe — and fails every command scoped to a repo root that
// names HEAD the way headFailure says. Passing the git fatal shape simulates
// the unborn HEAD; passing a bare error simulates a transport break. Anything
// else is a test failure: the sequence is pinned, not tolerated.
func unbornRepoDiffScript(t *testing.T, headFailure func(dir string, argv []string) error) func(argv []string, _ []byte) ([]byte, error) {
	return func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		dir, _ := argvCDir(argv)
		switch {
		case strings.Contains(joined, "diff --no-index"):
			// Render the untracked file the command names; the operand is its
			// workspace-absolute path (the last argument).
			var target string
			for _, a := range argv {
				if strings.HasPrefix(a, workspaceMount+"/") {
					target = a
				}
			}
			return []byte("diff --git a/" + target + " b/" + target + "\n--- a/" + target + "\n+++ b/" + target + "\n@@ -0,0 +1 @@\n+untracked\n"), nil
		case strings.Contains(joined, "ls-files"):
			switch dir {
			case reposManifestRootA:
				return []byte("src/one.txt\x00"), nil
			case reposManifestRootB:
				// An unborn HEAD tracks nothing: every file is untracked.
				return []byte("fresh/unborn-file.txt\x00"), nil
			default:
				// The workspace root's own baseline listing: the loose file.
				return []byte("scratch.txt\x00"), nil
			}
		case strings.Contains(joined, "rev-parse"):
			// A rev-parse that names HEAD is how a fix may probe for the
			// unborn state; --git-dir still succeeds because the repo
			// directory exists without a commit.
			if (dir == reposManifestRootA || dir == reposManifestRootB) && strings.Contains(joined, "HEAD") {
				if err := headFailure(dir, argv); err != nil {
					return nil, err
				}
			}
			return []byte(".git\n"), nil
		case strings.Contains(joined, "diff"):
			switch dir {
			case reposManifestRootA, reposManifestRootB:
				if strings.Contains(joined, "HEAD") {
					if err := headFailure(dir, argv); err != nil {
						return nil, err
					}
				}
				if dir == reposManifestRootA {
					return []byte("diff --git a/src/patched.txt b/src/patched.txt\n--- a/src/patched.txt\n+++ b/src/patched.txt\n@@ -1 +1 @@\n-old\n+new\n"), nil
				}
				// Repo B: an unborn HEAD has no tracked state to diff.
				return nil, nil
			}
			return nil, nil
		case argv[0] == "find":
			if slices.Contains(argv, "-type") {
				// The loose-file enumeration fallback: the same scratch file.
				return []byte(workspaceMount + "/scratch.txt\n"), nil
			}
			// A .git discovery in the diff flow would be unexpected; an empty
			// answer is the harmless one.
			return nil, nil
		}
		t.Fatalf("unexpected command %q in the multi-repo diff", argv)
		return nil, nil
	}
}

// TestSessionWorkspaceK8sMultiRepoDiffSurvivesUnbornHeadRepo pins the review
// finding: a managed repo whose HEAD is unborn (a clone that has not produced
// a commit yet) must NOT fail SessionWorkspaceDiff for the whole workspace.
// The tracked diff for that repo is empty; its untracked files still render;
// the healthy repo keeps its diff; the loose root file stays first-class.
// Discovering the unborn state with a rev-parse HEAD probe is allowed — the
// test does not constrain how the runner learns of it — but silently skipping
// the repo, mutating an index, or swallowing a transport failure is not.
func TestSessionWorkspaceK8sMultiRepoDiffSurvivesUnbornHeadRepo(t *testing.T) {
	ctx := context.Background()

	t.Run("unborn HEAD empties the tracked diff without failing the workspace", func(t *testing.T) {
		const pod = "ses-diff-unborn"

		s, ex := newManifestScriptedSession(t, pod)
		ex.response = unbornRepoDiffScript(t, func(dir string, argv []string) error {
			if dir == reposManifestRootB {
				return gitFatalFailure(gitSubcommand(argv), 128)
			}
			return nil
		})

		diff, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod)
		if err != nil {
			t.Fatalf("SessionWorkspaceDiff with an unborn-HEAD managed repo = %v, want nil", err)
		}
		// The healthy repo keeps its tracked diff AND its untracked file; the
		// unborn repo still contributes its untracked file; the loose root
		// file is still first-class.
		for _, want := range []string{
			"github/acme/atlas/src/patched.txt",
			"github/acme/atlas/src/one.txt",
			"gitlab/group/subgroup/tool/fresh/unborn-file.txt",
			"scratch.txt",
		} {
			if !strings.Contains(diff, want) {
				t.Errorf("SessionWorkspaceDiff = %q, want it to mention %q", diff, want)
			}
		}

		calls := ex.argvs()
		// Pin the intended sequence: the healthy repo's tracked diff ran once,
		// scoped to its root against HEAD.
		var healthyTracked int
		for _, argv := range commandsWithSubcommand(calls, "diff") {
			if dir, _ := argvCDir(argv); dir == reposManifestRootA && strings.Contains(strings.Join(argv, " "), "HEAD") {
				healthyTracked++
			}
		}
		if healthyTracked != 1 {
			t.Errorf("healthy repo tracked diff ran %d times, want exactly 1 (calls: %v)", healthyTracked, calls)
		}
		// Every repo's untracked files were enumerated: ls-files scoped to
		// each root, once.
		for _, root := range []string{reposManifestRootA, reposManifestRootB} {
			var n int
			for _, argv := range commandsWithSubcommand(calls, "ls-files") {
				if dir, _ := argvCDir(argv); dir == root {
					n++
				}
			}
			if n != 1 {
				t.Errorf("git ls-files scoped to %q ran %d times, want exactly 1", root, n)
			}
		}
		// Every untracked file — both repos' plus the loose root file — was
		// rendered by exactly one git diff --no-index naming its absolute path.
		for _, want := range []string{
			workspaceAbsPath("github/acme/atlas/src/one.txt"),
			workspaceAbsPath("gitlab/group/subgroup/tool/fresh/unborn-file.txt"),
			workspaceAbsPath("scratch.txt"),
		} {
			var n int
			for _, argv := range calls {
				if len(argv) > 0 && argv[len(argv)-1] == want && strings.Contains(strings.Join(argv, " "), "--no-index") {
					n++
				}
			}
			if n != 1 {
				t.Errorf("git diff --no-index rendered %q %d times, want exactly 1", want, n)
			}
		}
		// The unborn repo's tracked state was engaged, not skipped: its
		// tracked diff was attempted or its HEAD was probed — the tolerance is
		// for the failure, not for the repo.
		var engaged bool
		for _, argv := range calls {
			dir, _ := argvCDir(argv)
			if dir == reposManifestRootB && slices.Contains([]string{"diff", "rev-parse"}, gitSubcommand(argv)) {
				engaged = true
			}
		}
		if !engaged {
			t.Error("the unborn repo was skipped: neither its tracked diff nor a HEAD probe ran against it")
		}
		// Reading a diff never mutates an index — not even an unborn one.
		for _, argv := range calls {
			if slices.Contains(argv, "add") {
				t.Errorf("diff mutated the index with %q", argv)
			}
		}
	})

	t.Run("a transport failure still fails the diff", func(t *testing.T) {
		const pod = "ses-diff-unborn-transport"

		s, ex := newManifestScriptedSession(t, pod)
		ex.response = unbornRepoDiffScript(t, func(dir string, _ []string) error {
			if dir == reposManifestRootB {
				// Not a command failure: the exec stream itself broke. No
				// tolerance of an unborn HEAD may swallow this.
				return errors.New("exec stream broke")
			}
			return nil
		})

		if _, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod); err == nil {
			t.Error("SessionWorkspaceDiff = nil, want the transport failure surfaced")
		}
	})
}

// TestSessionWorkspaceK8sRootDiscardEnforcesLooseFileBoundUpFront pins the
// review finding: the root discard's loose-file phase must enumerate and count
// the workspace's non-repo files and enforce maxWorkspaceDiffUntrackedFiles
// BEFORE any destructive command. A workspace over the bound is refused with
// ErrWorkspaceTooLarge and NOTHING is destroyed — not a single loose file (no
// partial rm), and not the managed repos' tracked state either
// (no reset/checkout/clean): the refusal leaves the workspace exactly as it
// was. At exactly the bound the discard still proceeds.
func TestSessionWorkspaceK8sRootDiscardEnforcesLooseFileBoundUpFront(t *testing.T) {
	ctx := context.Background()

	// loosePaths are n deterministic workspace-root files that pass every
	// path filter, in the absolute form find reports them.
	loosePaths := func(n int) []string {
		paths := make([]string, 0, n)
		for i := range n {
			paths = append(paths, fmt.Sprintf(workspaceMount+"/scratch-%03d.txt", i))
		}
		return paths
	}
	// scriptLooseListing answers the two finds a root discard runs — the .git
	// discovery (no unmanaged repo directory) and the loose-file enumeration
	// (n files) — and lets every other command succeed, so a destructive
	// command that runs despite the refusal is observable, not masked.
	scriptLooseListing := func(ex *scriptedExec, n int) {
		loose := loosePaths(n)
		ex.response = func(argv []string, _ []byte) ([]byte, error) {
			if argv[0] != "find" {
				return nil, nil
			}
			if slices.Contains(argv, "-type") {
				return []byte(strings.Join(loose, "\n") + "\n"), nil
			}
			return nil, nil
		}
	}

	t.Run("over the bound refuses before any destructive command", func(t *testing.T) {
		const pod = "ses-discard-loose-over"
		const n = maxWorkspaceDiffUntrackedFiles + 1 // one file over the bound

		s, ex := newManifestScriptedSession(t, pod)
		scriptLooseListing(ex, n)

		err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, ".")
		if !errors.Is(err, ErrWorkspaceTooLarge) {
			t.Errorf("DiscardSessionFiles(.) with %d loose files = %v, want errors.Is ErrWorkspaceTooLarge", n, err)
		}
		calls := ex.argvs()
		// The refusal counts an enumeration: the loose files were listed
		// before the decision, not guessed.
		var enumerated bool
		for _, argv := range calls {
			if argv[0] == "find" && slices.Contains(argv, "-type") {
				enumerated = true
			}
		}
		if !enumerated {
			t.Error("the over-bound refusal came without enumerating the loose files (no find -type f ran)")
		}
		// No partial deletion: not one loose file was removed before the
		// refusal.
		if got := commandsWithSubcommand(calls, "rm"); len(got) != 0 {
			t.Errorf("over-bound root discard removed %d loose files before refusing (first: %q), want zero rm commands",
				len(got), got[0])
		}
		// The enforcement precedes ANY destructive command: the managed
		// repos' tracked state was not reset, checked out or cleaned either.
		for _, sub := range []string{"reset", "checkout", "clean"} {
			if got := commandsWithSubcommand(calls, sub); len(got) != 0 {
				t.Errorf("over-bound root discard still ran git %s against a managed repo: %v", sub, got)
			}
		}
	})

	t.Run("exactly at the bound the discard proceeds", func(t *testing.T) {
		const pod = "ses-discard-loose-at-bound"

		s, ex := newManifestScriptedSession(t, pod)
		scriptLooseListing(ex, maxWorkspaceDiffUntrackedFiles)

		if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, "."); err != nil {
			t.Fatalf("DiscardSessionFiles(.) with exactly %d loose files = %v, want nil",
				maxWorkspaceDiffUntrackedFiles, err)
		}
		if got := len(commandsWithSubcommand(ex.argvs(), "rm")); got != maxWorkspaceDiffUntrackedFiles {
			t.Errorf("root discard removed %d loose files at the bound, want all %d",
				got, maxWorkspaceDiffUntrackedFiles)
		}
	})
}
