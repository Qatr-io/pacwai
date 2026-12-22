package runner

import (
	"context"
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

// Security regressions found by @check in the multi-repo workspace and host
// allowlist paths. Everything here is local: scripted exec replaces pod exec,
// and the lifecycle tests use client-go's fake clientset.

const gitGlobalConfigRel = ".config/git/config"

func TestValidateSessionWorkspacePathProtectsGitGlobalConfig(t *testing.T) {
	for _, path := range []string{gitGlobalConfigRel} {
		t.Run(path, func(t *testing.T) {
			assertWorkspaceError(t, "ValidateSessionWorkspacePath", path,
				ValidateSessionWorkspacePath(path, false), ErrInvalidWorkspacePath)
		})
	}

	// A legitimate .config descendant remains usable; the protection is for the
	// global Git configuration, not for every .config path.
	if err := ValidateSessionWorkspacePath(".config/editor/settings.json", false); err != nil {
		t.Errorf("ValidateSessionWorkspacePath(.config/editor/settings.json) = %v, want nil", err)
	}
}

func TestSessionWorkspaceMockRejectsGitGlobalConfigWrites(t *testing.T) {
	m, ns, pod := startSessionWorkspace(t, "ses_workspace_git_global_config")
	_, err := m.WriteSessionFile(context.Background(), ns, pod, gitGlobalConfigRel, "[user]\n")
	assertWorkspaceError(t, "WriteSessionFile", gitGlobalConfigRel, err, ErrInvalidWorkspacePath)
}

// hasProtectedPathspecExclusion accepts the exact protected path or an exclusion
// rooted at .config/git (or narrower inside that subtree). It deliberately does
// NOT accept a blanket .config exclusion: .config/editor and the other .config
// descendants are legitimate user files and must remain discardable.
func hasProtectedPathspecExclusion(argv []string, protected string) bool {
	const gitConfigRoot = ".config/git"
	for _, arg := range argv {
		excluded, ok := strings.CutPrefix(arg, ":(exclude)")
		if !ok {
			continue
		}
		if excluded == protected {
			return true
		}
		if excluded == gitConfigRoot || strings.HasPrefix(excluded, gitConfigRoot+"/") {
			if strings.HasPrefix(protected, excluded+"/") {
				return true
			}
		}
	}
	return false
}

func TestSessionWorkspaceK8sRootDiscardProtectsGitGlobalConfig(t *testing.T) {
	const pod = "ses-discard-git-global-config"
	s, ex := newScriptedSession(t, sessionExecTestPod(pod))

	if err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, "."); err != nil {
		t.Fatalf("DiscardSessionFiles(.) = %v, want nil", err)
	}

	for _, sub := range []string{"reset", "checkout", "clean"} {
		commands := commandsWithSubcommand(ex.argvs(), sub)
		if len(commands) == 0 {
			t.Errorf("git %s did not run, so the protected-state exclusion was not exercised", sub)
			continue
		}
		for _, argv := range commands {
			if !hasProtectedPathspecExclusion(argv, gitGlobalConfigRel) {
				t.Errorf("git %s can reach %q: %q", sub, gitGlobalConfigRel, argv)
			}
		}
	}
}

func TestSessionWorkspaceK8sMultiRepoRootDiscardDoesNotRemoveGitGlobalConfig(t *testing.T) {
	const (
		pod       = "ses-discard-multi-git-global-config"
		configAbs = workspaceMount + "/" + gitGlobalConfigRel
		looseAbs  = workspaceMount + "/scratch.txt"
	)
	s, ex := newManifestScriptedSession(t, pod)
	findCalls := 0
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch {
		case strings.Contains(strings.Join(argv, " "), "rev-parse"):
			return []byte(".git\n"), nil
		case argv[0] == "find":
			findCalls++
			if findCalls == 1 {
				// The first find is the unmanaged-repository scan. There are no
				// orphan repositories in this case.
				return nil, nil
			}
			// The second find lists loose files. Deliberately include the
			// protected global Git configuration alongside an ordinary file;
			// the ordinary file proves cleanup was reached.
			return []byte(configAbs + "\n" + looseAbs + "\n"), nil
		default:
			return nil, nil
		}
	}

	if err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, "."); err != nil {
		t.Fatalf("DiscardSessionFiles(.) = %v, want nil", err)
	}

	var removedLoose bool
	for _, argv := range ex.argvs() {
		if argv[0] != "rm" {
			continue
		}
		if slices.Contains(argv, configAbs) {
			t.Errorf("root discard removed protected %q with %q", gitGlobalConfigRel, argv)
		}
		if slices.Contains(argv, looseAbs) {
			removedLoose = true
		}
	}
	if !removedLoose {
		t.Errorf("root discard never removed the ordinary loose file %q; cleanup was not exercised", looseAbs)
	}
}

func TestSessionWorkspaceK8sMultiRepoTargetedDiscardRefusesOrphanBelowParent(t *testing.T) {
	const (
		pod       = "ses-discard-orphan-below-parent"
		parentRel = "legacy"
		parentAbs = workspaceMount + "/" + parentRel
		orphanGit = parentAbs + "/orphan-repo/.git"
	)
	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case argv[0] == "realpath":
			return []byte(parentAbs + "\n"), nil
		case strings.Contains(joined, "rev-parse"):
			// The requested parent itself is not a repository.
			return nil, commandFailed(argv[0], 128)
		case argv[0] == "find":
			// A targeted scan must stay scoped to the requested parent. A
			// workspace-wide scan would also see unrelated repositories and
			// over-refuse targeted discards elsewhere in the workspace.
			if len(argv) < 2 || argv[1] != parentAbs {
				t.Errorf("targeted discard ran find outside the requested parent: %q", argv)
				return nil, nil
			}
			return []byte(orphanGit + "\n"), nil
		default:
			return nil, nil
		}
	}

	err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, parentRel)
	if !errors.Is(err, ErrWorkspaceUnmanagedRepo) {
		t.Errorf("DiscardSessionFiles(%q) = %v, want errors.Is ErrWorkspaceUnmanagedRepo", parentRel, err)
	}
	for _, sub := range []string{"reset", "checkout", "clean", "rm"} {
		if got := commandsWithSubcommand(ex.argvs(), sub); len(got) != 0 {
			t.Errorf("refusal ran destructive git %s before discovering the orphan: %v", sub, got)
		}
	}
	for _, argv := range ex.argvs() {
		if argv[0] == "rm" {
			t.Errorf("refused orphan-containing parent was removed recursively with %q", argv)
		}
	}
}

func TestSessionWorkspaceK8sMultiRepoTargetedDiscardAllowsUnrelatedPathWithoutOrphan(t *testing.T) {
	const (
		pod      = "ses-discard-unrelated-target"
		target   = "notes"
		targetAb = workspaceMount + "/" + target
	)
	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch {
		case argv[0] == "realpath":
			return []byte(targetAb + "\n"), nil
		case strings.Contains(strings.Join(argv, " "), "rev-parse"):
			return nil, commandFailed(argv[0], 128)
		case argv[0] == "find":
			if len(argv) < 2 || argv[1] != targetAb {
				t.Errorf("unrelated targeted discard ran find outside its requested path: %q", argv)
				return nil, nil
			}
			return nil, nil
		default:
			return nil, nil
		}
	}

	if err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, target); err != nil {
		t.Fatalf("DiscardSessionFiles(%q) without an orphan = %v, want nil", target, err)
	}
	if !slices.ContainsFunc(ex.argvs(), func(argv []string) bool {
		return argv[0] == "rm" && slices.Contains(argv, targetAb)
	}) {
		t.Errorf("unrelated targeted discard did not remove %q: %v", targetAb, ex.argvs())
	}
}

func TestSessionWorkspaceK8sMultiRepoDiscardFileInsideOrphanRefusesBeforeRemoval(t *testing.T) {
	const (
		pod       = "ses-discard-file-inside-orphan"
		fileRel   = "legacy/orphan-repo/keep.txt"
		fileAbs   = workspaceMount + "/" + fileRel
		orphanDir = workspaceMount + "/legacy/orphan-repo"
	)
	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch argv[0] {
		case "realpath":
			return []byte(fileAbs + "\n"), nil
		case "git":
			// git -C on a file fails, while git -C on its enclosing directory
			// discovers the orphan repository.
			if dir, _ := argvCDir(argv); dir == orphanDir {
				return []byte(".git\n"), nil
			}
			return nil, commandFailed(argv[0], 128)
		case "find":
			return []byte(orphanDir + "/.git\n"), nil
		default:
			return nil, nil
		}
	}

	err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, fileRel)
	if !errors.Is(err, ErrWorkspaceUnmanagedRepo) {
		t.Errorf("DiscardSessionFiles(%q) = %v, want errors.Is ErrWorkspaceUnmanagedRepo", fileRel, err)
	}
	for _, sub := range []string{"reset", "checkout", "clean", "rm"} {
		if got := commandsWithSubcommand(ex.argvs(), sub); len(got) != 0 {
			t.Errorf("refused file inside orphan ran destructive git %s: %v", sub, got)
		}
	}
	for _, argv := range ex.argvs() {
		if argv[0] == "rm" {
			t.Errorf("refused file inside orphan was removed with %q", argv)
		}
	}
}

func TestSessionWorkspaceK8sMultiRepoTargetedDiscardRefusesAncestorContainingManagedRoots(t *testing.T) {
	const (
		pod       = "ses-discard-ancestor-managed-roots"
		targetRel = "github"
		targetAbs = workspaceMount + "/" + targetRel
		rootA     = targetAbs + "/acme/atlas"
		rootB     = targetAbs + "/acme/tools"
	)
	// No existing sentinel specifically names an ancestor of managed roots.
	// ErrWorkspaceUnmanagedRepo is the conservative typed refusal already used
	// for repository directories this discard path must not destroy.
	manifest := `[
	  {"id":"rpo_a","provider":"github","base_url":"https://git.example.test","owner":"acme","name":"atlas","path":"github/acme/atlas"},
	  {"id":"rpo_b","provider":"github","base_url":"https://git.example.test","owner":"acme","name":"tools","path":"github/acme/tools"}
	]`
	podObj := sessionExecTestPod(pod)
	podObj.Spec.Containers = []corev1.Container{{
		Name: sessionContainerName,
		Env: []corev1.EnvVar{{
			Name:  workspaceReposManifestEnv,
			Value: manifest,
		}},
	}}
	s, ex := newScriptedSession(t, podObj)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		switch {
		case argv[0] == "realpath":
			return []byte(targetAbs + "\n"), nil
		case strings.Contains(strings.Join(argv, " "), "rev-parse"):
			return nil, commandFailed(argv[0], 128)
		case argv[0] == "find":
			if len(argv) < 2 || argv[1] != targetAbs {
				t.Errorf("targeted ancestor discard ran find outside %q: %q", targetAbs, argv)
				return nil, nil
			}
			return []byte(rootA + "/.git\n" + rootB + "/.git\n"), nil
		default:
			return nil, nil
		}
	}

	err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, targetRel)
	if !errors.Is(err, ErrWorkspaceUnmanagedRepo) {
		t.Errorf("DiscardSessionFiles(%q) containing managed roots = %v, want conservative errors.Is ErrWorkspaceUnmanagedRepo", targetRel, err)
	}
	for _, sub := range []string{"reset", "checkout", "clean", "rm"} {
		if got := commandsWithSubcommand(ex.argvs(), sub); len(got) != 0 {
			t.Errorf("refused ancestor discard ran destructive git %s against managed clones: %v", sub, got)
		}
	}
	for _, argv := range ex.argvs() {
		if argv[0] == "rm" && slices.Contains(argv, targetAbs) {
			t.Errorf("ancestor discard deleted managed clones with %q", argv)
		}
	}
}

func TestSessionWorkspaceK8sMultiRepoRootDiscardRefusesNestedGitBelowManagedRoot(t *testing.T) {
	const pod = "ses-discard-root-nested-git"
	managed := reposManifestRootA
	nestedGit := managed + "/vendor/sub/.git"
	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		if argv[0] != "find" {
			return nil, nil
		}
		if len(argv) < 2 || argv[1] != workspaceMount {
			t.Errorf("root discard ran repository discovery outside the workspace: %q", argv)
			return nil, nil
		}
		// The managed root is expected. Its initialized nested repository is
		// not: without deliberate recursive submodule cleanup, root discard
		// must fail closed instead of reporting a complete discard.
		return []byte(managed + "/.git\n" + nestedGit + "\n"), nil
	}

	err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, ".")
	if !errors.Is(err, ErrWorkspaceUnmanagedRepo) {
		t.Errorf("DiscardSessionFiles(.) with a nested .git below a managed root = %v, want errors.Is ErrWorkspaceUnmanagedRepo", err)
	}
	for _, sub := range []string{"reset", "checkout", "clean", "rm"} {
		if got := commandsWithSubcommand(ex.argvs(), sub); len(got) != 0 {
			t.Errorf("refused nested-repository root discard ran git %s: %v", sub, got)
		}
	}
}

func TestSessionWorkspaceK8sMultiRepoDiffIncludesRepoLocalGitConfigButNotWorkspaceRoot(t *testing.T) {
	const pod = "ses-diff-repo-local-git-config"
	s, ex := newManifestScriptedSession(t, pod)
	ex.response = func(argv []string, _ []byte) ([]byte, error) {
		joined := strings.Join(argv, " ")
		dir, _ := argvCDir(argv)
		switch {
		case strings.Contains(joined, "diff --no-index"):
			var target string
			for _, arg := range argv {
				if strings.HasPrefix(arg, workspaceMount+"/") {
					target = arg
				}
			}
			rel := strings.TrimPrefix(target, workspaceMount+"/")
			return []byte("diff --git a/" + rel + " b/" + rel +
				"\n--- a/" + rel + "\n+++ b/" + rel +
				"\n@@ -0,0 +1 @@\n+untracked\n"), nil
		case strings.Contains(joined, "ls-files"):
			switch dir {
			case reposManifestRootA:
				// Protection of the session's global Git config is anchored at
				// the workspace root. The same relative path inside a managed
				// repository is ordinary repository content.
				return []byte(gitGlobalConfigRel + "\x00"), nil
			case reposManifestRootB:
				return nil, nil
			default:
				// The workspace-root control: this identical relative path is
				// protected and must never be rendered.
				return []byte(gitGlobalConfigRel + "\x00"), nil
			}
		case strings.Contains(joined, "diff"):
			return nil, nil
		default:
			return nil, nil
		}
	}

	diff, err := s.SessionWorkspaceDiff(context.Background(), sessionExecTestNamespace, pod)
	if err != nil {
		t.Fatalf("SessionWorkspaceDiff = %v, want nil", err)
	}
	const repoLocal = "github/acme/atlas/" + gitGlobalConfigRel
	if !strings.Contains(diff, repoLocal) {
		t.Errorf("SessionWorkspaceDiff = %q, want repo-local %q", diff, repoLocal)
	}
	rootHeader := "diff --git a/" + gitGlobalConfigRel + " b/" + gitGlobalConfigRel
	if strings.Contains(diff, rootHeader) {
		t.Errorf("SessionWorkspaceDiff rendered protected workspace-root %q: %q", gitGlobalConfigRel, diff)
	}
}

func TestSessionWorkspaceK8sMultiRepoDiscardResolvesSymlinkBeforeRemoval(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		resolved string
	}{
		{
			name:     "escape",
			target:   "notes/link/secret.txt",
			resolved: "/etc/passwd",
		},
		{
			name:     "protected-state",
			target:   "notes/link/db",
			resolved: workspaceMount + "/.openvscode-server/data/db",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := "ses-discard-symlink-" + tc.name
			s, ex := newManifestScriptedSession(t, pod)
			ex.response = func(argv []string, _ []byte) ([]byte, error) {
				switch argv[0] {
				case "realpath":
					return []byte(tc.resolved + "\n"), nil
				case "git":
					// Without the containment check, the current runner reaches
					// its non-repo rm branch after this inspection fails.
					return nil, commandFailed(argv[0], 128)
				default:
					return nil, nil
				}
			}

			err := s.DiscardSessionFiles(context.Background(), sessionExecTestNamespace, pod, tc.target)
			if !errors.Is(err, ErrInvalidWorkspacePath) {
				t.Errorf("DiscardSessionFiles(%q) = %v, want errors.Is ErrInvalidWorkspacePath", tc.target, err)
			}
			for _, argv := range ex.argvs() {
				if argv[0] == "rm" {
					t.Errorf("discard removed through planted symlink with %q", argv)
				}
			}
		})
	}
}

func readyRepoSessionClient(t *testing.T) (*fake.Clientset, *K8sSession) {
	t.Helper()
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
	return client, NewK8sSession(client, sessionTestCfg())
}

func TestK8sSessionStartRejectsMalformedGitHostAllowlistBeforePodCreate(t *testing.T) {
	tests := []struct {
		name  string
		hosts []string
	}{
		{name: "nil", hosts: nil},
		{name: "empty slice", hosts: []string{}},
		{name: "empty entry", hosts: []string{""}},
		{name: "blank entry", hosts: []string{" "}},
		{name: "scheme", hosts: []string{"https://git.example.test"}},
		{name: "wildcard", hosts: []string{"*.example.test"}},
		{name: "path", hosts: []string{"git.example.test/repo"}},
		{name: "credentials", hosts: []string{"user@git.example.test"}},
		{name: "port below range", hosts: []string{"git.example.test:0"}},
		{name: "port above range", hosts: []string{"git.example.test:65536"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, s := readyRepoSessionClient(t)
			req := SessionRequest{
				SessionID:     "ses_repos_bad_hosts",
				WorkspaceSlug: "acme",
				Repos:         reposManifestRepos,
				AllowedHosts:  tc.hosts,
			}

			ns, pod, err := s.StartSession(context.Background(), req)
			if err == nil {
				t.Errorf("StartSession with AllowedHosts %q = (%q, %q, nil), want fail-closed error", tc.hosts, ns, pod)
			}
			pods, listErr := client.CoreV1().Pods("pacwai-acme").List(context.Background(), metav1.ListOptions{})
			if listErr != nil {
				t.Fatalf("list pods: %v", listErr)
			}
			if len(pods.Items) != 0 {
				t.Errorf("StartSession created %d pod(s) before rejecting AllowedHosts %q", len(pods.Items), tc.hosts)
			}
		})
	}
}

func TestK8sSessionStartDoesNotRequireHostAllowlistWithoutRepos(t *testing.T) {
	client, s := readyRepoSessionClient(t)
	req := SessionRequest{
		SessionID:     "ses_no_repos_no_hosts",
		WorkspaceSlug: "acme",
		AllowedHosts:  nil,
	}

	if _, _, err := s.StartSession(context.Background(), req); err != nil {
		t.Fatalf("StartSession without repos and without hosts = %v, want nil", err)
	}
	pods, err := client.CoreV1().Pods("pacwai-acme").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	if len(pods.Items) != 1 {
		t.Fatalf("pods = %d, want exactly 1", len(pods.Items))
	}
	c := containerByName(t, pods.Items[0].Spec.Containers, sessionContainerName)
	if got, ok := envValue(c, "PACWAI_GIT_ALLOWED_HOSTS"); ok {
		t.Errorf("repo-less session transported PACWAI_GIT_ALLOWED_HOSTS = %q, want no allowlist env", got)
	}
}
