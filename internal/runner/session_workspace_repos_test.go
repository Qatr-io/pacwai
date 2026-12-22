package runner

// Multi-repo workspace contract tests for the PVC-clone slice (plan sections
// 3, 4 and 6).
//
// Two halves, same observable contract:
//   - the MOCK half (session_workspace style): a session started with repo
//     links presents its managed repo roots; diff prefixes patches with the
//     repo's workspace-relative path, non-repo files are first-class, and
//     discard is scoped per repo by longest prefix.
//   - the K8s half (scriptedExec style, as in session_workspace_exec_test.go):
//     the commands the runner builds are scoped per repo (-C <repo root>,
//     repo-Relative pathspecs), root discard aggregates every managed repo,
//     and an unmanaged repo directory makes root discard refuse with a typed
//     error instead of pretending to clean everything.
//
// The pod half: the manifest reaches the pod as PACWAI_WORKSPACE_REPOS
// (sanitized metadata, never a token) and GIT_CONFIG_GLOBAL points the pod at
// the fixed global git config the entrypoint writes.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The compile-time assertions are the RED of this slice: SessionRepo and the
// session-request fields the plan pins ("Contrats techniques partagés par les
// tests") must exist before any behavior below compiles.
var (
	_ = SessionRepo{
		ID: "rpo_1", Provider: "github", BaseURL: "https://git.example.test",
		Owner: "acme", Name: "atlas", Path: "github/acme/atlas",
	}
	_ = SessionRequest{
		UserID: "usr_1", ProjectID: "prj_1",
		PersistentStorage: true, StorageSize: "20Gi",
	}
)

// The typed sentinel the plan requires when a root discard would leave an
// unmanaged repo directory silently intact.
var _ = ErrWorkspaceUnmanagedRepo

// The two fixture repos shared by the K8s scripted tests: a flat GitHub repo
// and a GitLab repo with a subgroup owner (the nested-path case).
var (
	reposManifestRepos = []SessionRepo{
		{ID: "rpo_a", Provider: "github", BaseURL: "https://git.example.test", Owner: "acme", Name: "atlas", Path: "github/acme/atlas"},
		{ID: "rpo_b", Provider: "gitlab", BaseURL: "https://gitlab.example.test", Owner: "group/subgroup", Name: "tool", Path: "gitlab/group/subgroup/tool"},
	}
	reposManifestRootA = workspaceMount + "/github/acme/atlas"
	reposManifestRootB = workspaceMount + "/gitlab/group/subgroup/tool"
)

// reposManifestJSON is the exact manifest shape the pod receives: the
// sanitized SessionRepo metadata (snake_case wire keys), never a token.
const reposManifestJSON = `[
  {"id":"rpo_a","provider":"github","base_url":"https://git.example.test","owner":"acme","name":"atlas","path":"github/acme/atlas"},
  {"id":"rpo_b","provider":"gitlab","base_url":"https://gitlab.example.test","owner":"group/subgroup","name":"tool","path":"gitlab/group/subgroup/tool"}
]`

// TestBuildSessionPodInjectsRepoManifest pins the pod transport: every repo
// link arrives as one PACWAI_WORKSPACE_REPOS manifest entry carrying the
// metadata the entrypoint needs (id, provider, base_url, owner, name, path),
// and the manifest never carries the PAT or any token field. GIT_CONFIG_GLOBAL
// points at the fixed global git config the entrypoint maintains (plan §6).
func TestBuildSessionPodInjectsRepoManifest(t *testing.T) {
	req := SessionRequest{
		SessionID:     "ses_repos_1",
		WorkspaceSlug: "acme",
		GitToken:      "git-pat-must-not-appear-in-manifest",
		Repos:         reposManifestRepos,
	}
	pod := buildSessionPod(req, "pacwai-acme", "ses-repos-1", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)

	got, ok := envValue(c, "PACWAI_WORKSPACE_REPOS")
	if !ok {
		t.Fatalf("env PACWAI_WORKSPACE_REPOS is missing — the entrypoint cannot clone without the manifest")
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(got), &entries); err != nil {
		t.Fatalf("PACWAI_WORKSPACE_REPOS is not a JSON array: %v\n%s", err, got)
	}
	if len(entries) != len(reposManifestRepos) {
		t.Fatalf("manifest has %d entries, want %d:\n%s", len(entries), len(reposManifestRepos), got)
	}
	byID := map[string]map[string]any{}
	for _, e := range entries {
		id, _ := e["id"].(string)
		byID[id] = e
	}
	for _, want := range reposManifestRepos {
		e, ok := byID[want.ID]
		if !ok {
			t.Errorf("manifest is missing repo %q:\n%s", want.ID, got)
			continue
		}
		for key, wantVal := range map[string]string{
			"provider": want.Provider,
			"base_url": want.BaseURL,
			"owner":    want.Owner,
			"name":     want.Name,
			"path":     want.Path,
		} {
			if e[key] != wantVal {
				t.Errorf("manifest repo %q field %s = %v, want %q", want.ID, key, e[key], wantVal)
			}
		}
		for key := range e {
			if strings.Contains(key, "token") || strings.Contains(key, "secret") {
				t.Errorf("manifest repo %q carries credential field %q", want.ID, key)
			}
		}
	}
	if strings.Contains(got, req.GitToken) {
		t.Errorf("manifest embeds the git PAT:\n%s", got)
	}

	if v, ok := envValue(c, "GIT_CONFIG_GLOBAL"); !ok || v != workspaceMount+"/.config/git/config" {
		t.Errorf("GIT_CONFIG_GLOBAL = (%q, %v), want %q present", v, ok, workspaceMount+"/.config/git/config")
	}
}

// TestK8sSessionStartTransportRepoManifest pins the full StartSession path
// against a fake API server: the manifest survives the round trip into the
// created pod's env. The fake client has no kubelet, so the create reactor
// records the Ready status a real clone-complete pod would report; this keeps
// the test on the manifest contract instead of exercising the separate pending,
// failed, and ready readiness-state tests.
func TestK8sSessionStartTransportRepoManifest(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		created, ok := action.(k8stesting.CreateAction)
		if !ok {
			return false, nil, nil
		}
		pod, ok := created.GetObject().(*corev1.Pod)
		if !ok {
			return false, nil, nil
		}
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: sessionContainerName, Ready: true}}
		return false, nil, nil
	})
	s := NewK8sSession(client, sessionTestCfg())
	req := SessionRequest{
		SessionID:     "ses_repos_2",
		WorkspaceSlug: "acme",
		GitToken:      "git-pat-must-not-appear-in-manifest",
		Repos:         reposManifestRepos,
		AllowedHosts:  []string{"git.example.test", "[::1]:8443", "gitlab.example.test:8443"},
	}

	ns, podName, err := s.StartSession(ctx, req)
	if err != nil {
		t.Fatalf("StartSession = %v, want nil", err)
	}
	pod, err := client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get created pod %q in %q: %v", podName, ns, err)
	}
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)
	if _, ok := envValue(c, "PACWAI_WORKSPACE_REPOS"); !ok {
		t.Error("created pod is missing PACWAI_WORKSPACE_REPOS")
	}
	if got, ok := envValue(c, "PACWAI_GIT_ALLOWED_HOSTS"); !ok || got != strings.Join(req.AllowedHosts, ",") {
		t.Errorf("PACWAI_GIT_ALLOWED_HOSTS = (%q, %v), want %q present", got, ok, strings.Join(req.AllowedHosts, ","))
	}
}

// TestBuildSessionPodOmitsRepoManifestWithoutRepos pins the non-regression:
// a session without repo links gets NO manifest env — it keeps the historical
// local-baseline behavior untouched.
func TestBuildSessionPodOmitsRepoManifestWithoutRepos(t *testing.T) {
	req := SessionRequest{SessionID: "ses_repos_3", WorkspaceSlug: "acme", GitToken: "git-pat"}
	pod := buildSessionPod(req, "pacwai-acme", "ses-repos-3", sessionTestCfg())
	c := containerByName(t, pod.Spec.Containers, sessionContainerName)
	if _, ok := envValue(c, "PACWAI_WORKSPACE_REPOS"); ok {
		t.Error("a repo-less session must NOT set PACWAI_WORKSPACE_REPOS; legacy sessions keep their historical baseline")
	}
}

// ---------------------------------------------------------------------------
// Mock half: observable multi-repo diff/discard through the public API.
// ---------------------------------------------------------------------------

func startSessionWorkspaceWithRepos(t *testing.T, sessionID string, repos []SessionRepo) (*MockSession, string, string) {
	t.Helper()
	m := NewMockSession()
	ns, pod, err := m.StartSession(context.Background(), SessionRequest{
		SessionID:     sessionID,
		WorkspaceSlug: "acme",
		Repos:         repos,
	})
	if err != nil {
		t.Fatalf("StartSession(%q) = %v, want nil", sessionID, err)
	}
	return m, ns, pod
}

// TestSessionWorkspaceMockMultiRepoDiffAndDiscard pins the shared contract on
// the mock: managed repo roots exist after a start with links; diff reports
// files inside each repo AND files outside any repo; discard of a repo path
// touches only that repo; protected paths stay refused.
func TestSessionWorkspaceMockMultiRepoDiffAndDiscard(t *testing.T) {
	m, ns, pod := startSessionWorkspaceWithRepos(t, "ses_ws_multirepo", reposManifestRepos)
	ctx := context.Background()

	// The managed roots are presented at the canonical workspace paths.
	entries, err := m.ListSessionFiles(ctx, ns, pod, ".")
	if err != nil {
		t.Fatalf("ListSessionFiles(.) = %v, want nil", err)
	}
	for _, want := range []string{"github", "gitlab"} {
		var found bool
		for _, e := range entries {
			if e.Path == want && e.Dir {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("root listing %v has no managed repo directory %q", entries, want)
		}
	}

	const (
		repoAFile = "github/acme/atlas/README.md"
		repoBFile = "gitlab/group/subgroup/tool/main.go"
		looseFile = "scratch.txt"
	)
	for _, p := range []string{repoAFile, repoBFile, looseFile} {
		if _, err := m.WriteSessionFile(ctx, ns, pod, p, "content of "+p+"\n"); err != nil {
			t.Fatalf("WriteSessionFile(%q) = %v, want nil", p, err)
		}
	}

	diff, err := m.SessionWorkspaceDiff(ctx, ns, pod)
	if err != nil {
		t.Fatalf("SessionWorkspaceDiff = %v, want nil", err)
	}
	for _, want := range []string{repoAFile, repoBFile, looseFile} {
		if !strings.Contains(diff, want) {
			t.Errorf("SessionWorkspaceDiff = %q, want it to mention %q", diff, want)
		}
	}

	// Discard of one repo's path touches only that repo.
	if err := m.DiscardSessionFiles(ctx, ns, pod, "github/acme/atlas"); err != nil {
		t.Fatalf("DiscardSessionFiles(repo A) = %v, want nil", err)
	}
	_, err = m.ReadSessionFile(ctx, ns, pod, repoAFile)
	assertWorkspaceError(t, "ReadSessionFile after repo-A discard", repoAFile, err, ErrWorkspaceFileNotFound)
	for _, kept := range []string{repoBFile, looseFile} {
		if _, err := m.ReadSessionFile(ctx, ns, pod, kept); err != nil {
			t.Errorf("DiscardSessionFiles(repo A) destroyed %q: %v", kept, err)
		}
	}

	// An exact non-repo file discard removes only that file.
	if _, err := m.WriteSessionFile(ctx, ns, pod, looseFile, "again\n"); err != nil {
		t.Fatalf("WriteSessionFile(loose) = %v, want nil", err)
	}
	if err := m.DiscardSessionFiles(ctx, ns, pod, looseFile); err != nil {
		t.Fatalf("DiscardSessionFiles(exact loose file) = %v, want nil", err)
	}
	_, err = m.ReadSessionFile(ctx, ns, pod, looseFile)
	assertWorkspaceError(t, "ReadSessionFile after exact discard", looseFile, err, ErrWorkspaceFileNotFound)
	if _, err := m.ReadSessionFile(ctx, ns, pod, repoBFile); err != nil {
		t.Errorf("exact-file discard destroyed repo B: %v", err)
	}

	// Protected state stays refused even with repos mounted.
	_, err = m.WriteSessionFile(ctx, ns, pod, ".config/opencode/cli.json", "{}")
	assertWorkspaceError(t, "WriteSessionFile(protected)", ".config/opencode/cli.json", err, ErrInvalidWorkspacePath)
}

// ---------------------------------------------------------------------------
// Kubernetes half: command construction for multi-repo diff/discard, via the
// scripted exec harness (no cluster).
// ---------------------------------------------------------------------------

// newManifestScriptedSession builds a K8sSession whose fake clientset holds
// the caller's own target pod, seeded with the multi-repo manifest in the
// pod spec: the session container carrying PACWAI_WORKSPACE_REPOS — the
// env-based manifest shape buildSessionPod produces at start. The runner
// reads the manifest from the pod spec and never runs a command to fetch
// it, so the harness seeds the manifest where the implementation looks for
// it. There is no exec-side probe on purpose: a probe answering manifest
// queries would fire in the legacy flow and mask the pod-spec contract.
// Each test passes its own pod name, so the seeded pod is the pod the
// operation targets.
func newManifestScriptedSession(t *testing.T, podName string) (*K8sSession, *scriptedExec) {
	t.Helper()
	pod := sessionExecTestPod(podName)
	pod.Spec.Containers = []corev1.Container{{
		Name: sessionContainerName,
		Env: []corev1.EnvVar{{
			Name:  workspaceReposManifestEnv,
			Value: reposManifestJSON,
		}},
	}}
	return newScriptedSession(t, pod)
}

// gitSubcommand returns the subcommand of a recorded argv: the first
// non-flag field after any "-C <dir>" pair.
func gitSubcommand(argv []string) string {
	for i := 0; i < len(argv); i++ {
		switch {
		case argv[i] == "-C":
			i++ // consume the directory together with the flag
		case argv[i] == "git":
		case strings.HasPrefix(argv[i], "-"):
		default:
			return argv[i]
		}
	}
	return ""
}

func argvCDir(argv []string) (string, bool) {
	for i, a := range argv {
		if a == "-C" && i+1 < len(argv) {
			return argv[i+1], true
		}
	}
	return "", false
}

// commandsWithSubcommand returns every recorded argv whose subcommand is sub.
func commandsWithSubcommand(argvs [][]string, sub string) [][]string {
	var out [][]string
	for _, argv := range argvs {
		if gitSubcommand(argv) == sub {
			out = append(out, argv)
		}
	}
	return out
}

// TestSessionWorkspaceK8sMultiRepoDiscardScopesPerRepo pins the longest-prefix
// mapping on the Kubernetes side: discarding a path inside one repo runs the
// reset/checkout/clean sequence scoped to THAT repo root (-C) with a
// repo-relative literal pathspec — never against the other repo, never with a
// workspace-root-scoped clean that could sweep the whole workspace.
func TestSessionWorkspaceK8sMultiRepoDiscardScopesPerRepo(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-discard-repo"

	s, ex := newManifestScriptedSession(t, pod)
	const rel = "github/acme/atlas/notes/discard-me.txt"
	if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, rel); err != nil {
		t.Fatalf("DiscardSessionFiles(%q) = %v, want nil", rel, err)
	}

	calls := ex.argvs()
	for _, sub := range []string{"reset", "checkout", "clean"} {
		cmds := commandsWithSubcommand(calls, sub)
		if len(cmds) != 1 {
			t.Errorf("git %s ran %d times (%v), want exactly 1 scoped to the target repo", sub, len(cmds), calls)
			continue
		}
		argv := cmds[0]
		dir, ok := argvCDir(argv)
		if !ok || dir != reposManifestRootA {
			t.Errorf("git %s ran as %q, want -C %q", sub, argv, reposManifestRootA)
		}
		// The pathspec is relative to the repo root, not the workspace.
		if !slices.Contains(argv, ":(literal)notes/discard-me.txt") {
			t.Errorf("git %s = %q, want the repo-relative literal pathspec %q", sub, argv, ":(literal)notes/discard-me.txt")
		}
		if slices.Contains(argv, ":(literal)github/acme/atlas/notes/discard-me.txt") {
			t.Errorf("git %s = %q still carries the workspace-relative pathspec", sub, argv)
		}
	}
	for _, argv := range calls {
		if strings.Contains(strings.Join(argv, " "), reposManifestRootB) {
			t.Errorf("a discard of repo A ran a command against repo B: %q", argv)
		}
	}
	for _, argv := range commandsWithSubcommand(calls, "clean") {
		if slices.Contains(argv, "-x") {
			t.Errorf("git clean ran with -x: %q", argv)
		}
	}
}

// TestSessionWorkspaceK8sRootDiscardAggregatesManagedRepos pins the root
// case: one discard of "." drives the full reset/checkout/clean sequence
// against EVERY managed repo root — no repo is silently skipped.
func TestSessionWorkspaceK8sRootDiscardAggregatesManagedRepos(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-discard-root-multi"

	s, ex := newManifestScriptedSession(t, pod)
	if err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, "."); err != nil {
		t.Fatalf("DiscardSessionFiles(.) = %v, want nil", err)
	}

	calls := ex.argvs()
	for _, root := range []string{reposManifestRootA, reposManifestRootB} {
		for _, sub := range []string{"reset", "checkout", "clean"} {
			var scoped bool
			for _, argv := range commandsWithSubcommand(calls, sub) {
				if dir, ok := argvCDir(argv); ok && dir == root {
					scoped = true
					if sub == "clean" && slices.Contains(argv, "-x") {
						t.Errorf("git clean ran with -x: %q", argv)
					}
				}
			}
			if !scoped {
				t.Errorf("root discard skipped git %s for managed repo %q (calls: %v)", sub, root, calls)
			}
		}
	}
}

// TestSessionWorkspaceK8sRootDiscardRefusesUnmanagedRepoDir pins the orphan
// rule: when the workspace holds a repo directory that is NOT in the manifest
// (an unlink orphan, a partial old clone), a root discard refuses with a
// typed error instead of claiming to have cleaned everything — and it refuses
// BEFORE running any destructive command.
func TestSessionWorkspaceK8sRootDiscardRefusesUnmanagedRepoDir(t *testing.T) {
	ctx := context.Background()
	const (
		pod   = "ses-discard-orphan"
		stray = workspaceMount + "/legacy/team/old-repo"
	)

	s, ex := newManifestScriptedSession(t, pod)
	// Every directory the runner discovers looks like a git repository; the
	// stray one is not in the manifest, so root discard must refuse.
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "rev-parse"):
			return []byte(".git\n"), nil
		case argv[0] == "find":
			return []byte(stray + "\n"), nil
		default:
			return nil, nil
		}
	}

	err := s.DiscardSessionFiles(ctx, sessionExecTestNamespace, pod, ".")
	if !errors.Is(err, ErrWorkspaceUnmanagedRepo) {
		t.Errorf("DiscardSessionFiles(.) with an unmanaged repo dir = %v, want errors.Is ErrWorkspaceUnmanagedRepo", err)
	}
	for _, sub := range []string{"reset", "checkout", "clean", "rm"} {
		if got := commandsWithSubcommand(ex.argvs(), sub); len(got) != 0 {
			t.Errorf("refused root discard still ran git %s: %v", sub, got)
		}
	}
}

// TestSessionWorkspaceK8sMultiRepoDiffPrefixesAndIncludesNonRepo pins the
// diff contract for multi-repo workspaces: patches from each managed repo are
// prefixed with the repo's workspace-relative path, files outside any repo
// still appear (they never vanish from the diff), and the index is never
// mutated.
func TestSessionWorkspaceK8sMultiRepoDiffPrefixesAndIncludesNonRepo(t *testing.T) {
	ctx := context.Background()
	const pod = "ses-diff-multi"

	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		dir, _ := argvCDir(argv)
		switch {
		case strings.Contains(joined, "rev-parse"):
			return []byte(".git\n"), nil
		case strings.Contains(joined, "diff --no-index"):
			// Echo a patch naming the untracked path it was asked about.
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
				return []byte("src/two.txt\x00"), nil
			default:
				return []byte("scratch.txt\x00"), nil
			}
		case strings.Contains(joined, "diff"):
			switch dir {
			case reposManifestRootA:
				return []byte("diff --git a/src/patched.txt b/src/patched.txt\n--- a/src/patched.txt\n+++ b/src/patched.txt\n@@ -1 +1 @@\n-old\n+new\n"), nil
			case reposManifestRootB:
				return []byte("diff --git a/src/other.txt b/src/other.txt\n--- a/src/other.txt\n+++ b/src/other.txt\n@@ -1 +1 @@\n-old\n+new\n"), nil
			}
			return nil, nil
		default:
			return nil, nil
		}
	}

	diff, err := s.SessionWorkspaceDiff(ctx, sessionExecTestNamespace, pod)
	if err != nil {
		t.Fatalf("SessionWorkspaceDiff = %v, want nil", err)
	}
	// Every managed repo's changes are prefixed with its workspace-relative
	// root; non-repo files are first-class additions.
	for _, want := range []string{
		"github/acme/atlas/src/patched.txt",
		"github/acme/atlas/src/one.txt",
		"gitlab/group/subgroup/tool/src/other.txt",
		"gitlab/group/subgroup/tool/src/two.txt",
		"scratch.txt",
	} {
		if !strings.Contains(diff, want) {
			t.Errorf("SessionWorkspaceDiff = %q, want it to mention %q", diff, want)
		}
	}
	for _, argv := range ex.argvs() {
		if slices.Contains(argv, "add") {
			t.Errorf("diff mutated the index with %q", argv)
		}
	}
}
