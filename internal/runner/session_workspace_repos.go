// The shared multi-repo workspace contract (plan §3/§4/§6): a session whose
// project links repositories presents one managed repo per manifest entry, and
// the file API's diff and discard answer for the WHOLE workspace — per-repo
// scoping by longest prefix, root aggregation over every managed repo, and a
// typed refusal when an unmanaged repo directory would be left silently intact.
//
// The manifest itself is read from the pod spec — the PACWAI_WORKSPACE_REPOS
// env buildSessionPod injected at start — and never by running a command in
// the pod. Two reasons: the pod spec is the authoritative record of what the
// session was started with (it survives a runner restart, while an in-memory
// cache would not), and the workspace command sequences stay exactly as they
// were per mode, so a repo-less session keeps its historical command set.
//
// The typed sentinel ErrWorkspaceUnmanagedRepo is the plan's §4/§6 answer for
// an unlink orphan or a partial old clone: a root discard refuses with it
// instead of claiming to have cleaned everything.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// workspaceReposManifestEnv is the pod env carrying the tokenless multi-repo
// manifest (plan §3/§6). buildSessionPod sets it when the request has repos;
// its absence is the repo-less (legacy) session.
const workspaceReposManifestEnv = "PACWAI_WORKSPACE_REPOS"

// ErrWorkspaceUnmanagedRepo means a workspace-root discard found a repository
// directory that is NOT in the session's managed repo manifest (an unlink
// orphan, a partial old clone): the discard refuses with this typed error
// instead of claiming to have cleaned everything while leaving the stray repo
// silently intact (plan §4/§6). It is a conflict the caller must resolve
// explicitly — the runner never deletes or resets an unmanaged repo on its
// own.
var ErrWorkspaceUnmanagedRepo = errors.New("workspace contains an unmanaged repository directory")

// workspaceReposManifest reads the session's multi-repo manifest from the pod
// spec: the PACWAI_WORKSPACE_REPOS env the runner injected when the session
// started. It returns nil, nil for a repo-less (legacy) session — the pod
// simply has no such env — and fails closed on a manifest the runner could not
// have produced (malformed JSON, a path outside the workspace contract, or a
// duplicate): such a pod is not a session this runner should serve file APIs
// against.
func (s *K8sSession) workspaceReposManifest(ctx context.Context, ns, pod string) ([]SessionRepo, error) {
	podObj, err := s.client.CoreV1().Pods(ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q not found: %w",
				pod, ns, ErrSessionWorkspaceNotReady)
		}
		return nil, fmt.Errorf("k8s session runner: get session pod %q in namespace %q: %w: %w",
			pod, ns, err, ErrSessionWorkspaceNotReady)
	}
	for _, container := range podObj.Spec.Containers {
		if container.Name != sessionContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name != workspaceReposManifestEnv || env.Value == "" {
				continue
			}
			var repos []SessionRepo
			if err := json.Unmarshal([]byte(env.Value), &repos); err != nil {
				return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q carries a malformed %s manifest: %w",
					pod, ns, workspaceReposManifestEnv, err)
			}
			if err := validateSessionRepoManifest(repos); err != nil {
				return nil, fmt.Errorf("k8s session runner: session pod %q in namespace %q: %w", pod, ns, err)
			}
			return repos, nil
		}
	}
	return nil, nil
}

// validateSessionRepoManifest re-checks what the entrypoint re-checks before
// cloning (plan §3): every path is a workspace-relative path this API could
// have produced — no traversal, no protected state, no leading "-" — and no
// two repos claim the same path (a collision would make the longest-prefix
// mapping ambiguous).
func validateSessionRepoManifest(repos []SessionRepo) error {
	seen := make(map[string]struct{}, len(repos))
	for i, repo := range repos {
		if _, err := cleanWorkspaceRelPath(repo.Path, false); err != nil {
			return fmt.Errorf("manifest repo %d (%q) has an invalid workspace path %q: %w", i, repo.ID, repo.Path, err)
		}
		if _, dup := seen[repo.Path]; dup {
			return fmt.Errorf("manifest repo %d (%q) duplicates the workspace path %q", i, repo.ID, repo.Path)
		}
		seen[repo.Path] = struct{}{}
	}
	return nil
}

// workspaceManagedRepoRoots maps the manifest to the repos' absolute roots
// under the workspace mount, in the manifest's order.
func workspaceManagedRepoRoots(repos []SessionRepo) []string {
	roots := make([]string, 0, len(repos))
	for _, repo := range repos {
		roots = append(roots, workspaceAbsPath(repo.Path))
	}
	return roots
}

// sessionWorkspaceRepoRoots is the mock half of the manifest: the validated
// workspace-relative roots a started session presents. Entries that do not
// satisfy the path contract are dropped — the mock never presents a tree the
// real runner would refuse.
func sessionWorkspaceRepoRoots(repos []SessionRepo) []string {
	var roots []string
	for _, repo := range repos {
		if repo.Path == "" {
			continue
		}
		if _, err := cleanWorkspaceRelPath(repo.Path, false); err != nil {
			continue
		}
		roots = append(roots, repo.Path)
	}
	return roots
}

// workspaceRepoForPath returns the managed root that longest-prefixes abs —
// the plan's mapping rule (§3: "le plus long préfixe de racine de repo
// enregistrée, pas une profondeur fixe"). Nested owner paths (a GitLab
// subgroup) are simply longer roots, so the same rule covers them.
func workspaceRepoForPath(roots []string, abs string) (string, bool) {
	best := ""
	for _, root := range roots {
		if (abs == root || strings.HasPrefix(abs, root+"/")) && len(root) > len(best) {
			best = root
		}
	}
	return best, best != ""
}

// workspaceChildBelow returns the first path segment of a managed repo root
// that lies directly below a listing prefix, so the root presents itself as a
// directory in its parent's listing even before any file exists below it.
// prefix is "" for the workspace root or "rel/" for a deeper listing; ok is
// false when the root is not below prefix — including the exact-root case,
// where the listing's children come from the files below the root.
func workspaceChildBelow(root, prefix string) (string, bool) {
	if root == "" || root == workspaceRootRel {
		return "", false
	}
	rest := root
	if prefix != "" {
		var ok bool
		rest, ok = strings.CutPrefix(root, prefix)
		if !ok || rest == "" {
			return "", false
		}
	}
	name, _, _ := strings.Cut(rest, "/")
	if name == "" {
		return "", false
	}
	return prefix + name, true
}

// workspaceDiscardRepo runs the discard sequence scoped to ONE managed repo:
// reset the index, restore the worktree from HEAD, then clean — the same order
// and tolerance as the single-repo flow, but with -C <root> and a
// repo-relative literal pathspec, so no step can reach another repo or the
// workspace around it. rel is the path relative to the repo root; "." discards
// the whole repo.
//
// No protected-state excludes: the API boundary already refuses protected
// input paths, and a repo's own same-named directories are user content, not
// session state. clean still runs WITHOUT -x, and reset/checkout tolerate a
// path git has never seen (a brand-new file is in neither index nor HEAD).
func (s *K8sSession) workspaceDiscardRepo(ctx context.Context, ns, pod, root, rel string) error {
	spec := workspaceGitPathspec(rel)
	gitAt := func(args ...string) ([]byte, error) {
		return s.workspaceExec(ctx, ns, pod, nil, append([]string{"git", "-C", root}, args...)...)
	}
	for _, step := range [][]string{
		{"reset", "-q", "--", spec},
		{"checkout", "HEAD", "--", spec},
	} {
		if _, err := gitAt(step...); err != nil {
			if workspaceCommandFailed(err) {
				continue
			}
			return fmt.Errorf("k8s session runner: cannot discard %q in repo %q: %w", rel, root, err)
		}
	}
	if _, err := gitAt("clean", "-fd", "--", spec); err != nil {
		return fmt.Errorf("k8s session runner: cannot discard %q in repo %q: %w", rel, root, err)
	}
	return nil
}

// discardSessionFilesMultiRepo is the manifest-bearing discard: a path inside
// a managed repo is discarded within that repo; a path outside every repo is a
// non-repo path (removed as-is, but never an unmanaged repo or an ancestor of
// one); "." aggregates every managed repo and then removes the remaining
// non-repo files — refusing first if any unmanaged repo directory is present
// or the non-repo files exceed the workspace bound, in both cases before ANY
// destructive command.
func (s *K8sSession) discardSessionFilesMultiRepo(ctx context.Context, ns, pod, rel string, repos []SessionRepo) error {
	roots := workspaceManagedRepoRoots(repos)
	if rel != workspaceRootRel {
		abs := workspaceAbsPath(rel)
		if root, ok := workspaceRepoForPath(roots, abs); ok {
			repoRel := "."
			if inner, ok := strings.CutPrefix(abs, root+"/"); ok {
				repoRel = inner
			}
			return s.workspaceDiscardRepo(ctx, ns, pod, root, repoRel)
		}
		return s.discardWorkspaceNonRepoPath(ctx, ns, pod, rel, roots)
	}
	// Root discard: refuse BEFORE any destructive command when the workspace
	// holds a repo directory the manifest does not manage (plan §4/§6).
	if err := s.refuseUnmanagedRepoDirs(ctx, ns, pod, roots); err != nil {
		return err
	}
	// Enumerate and bound the loose set before ANY destructive command. The
	// same list is reused for removal below, so counting and deletion cannot
	// disagree and an over-bound workspace is refused without partial cleanup.
	loose, err := s.enumerateWorkspaceLooseFiles(ctx, ns, pod, roots)
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := s.workspaceDiscardRepo(ctx, ns, pod, root, "."); err != nil {
			return err
		}
	}
	return s.discardWorkspaceLooseFiles(ctx, ns, pod, loose)
}

// refuseUnmanagedRepoDirs discovers every repository directory in the
// workspace and refuses with ErrWorkspaceUnmanagedRepo when one is not a
// managed root. The entrypoint deliberately creates NO outer repository in
// multi-repo mode, so a .git anywhere else — a legacy-layout leftover on the
// retained PVC, a partial old clone — is exactly the orphan this refusal
// exists for.
func (s *K8sSession) refuseUnmanagedRepoDirs(ctx context.Context, ns, pod string, roots []string) error {
	out, err := s.workspaceExec(ctx, ns, pod, nil,
		"find", workspaceMount, "-name", ".git", "-prune", "-print")
	if err != nil {
		return fmt.Errorf("k8s session runner: cannot discover the session workspace's repository directories: %w", err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		dir := strings.TrimSpace(line)
		// find reports the .git entry itself; the repository directory is its
		// parent. A hand-built listing may already name the repo directory.
		dir = strings.TrimSuffix(dir, "/.git")
		if dir == "" || slices.Contains(roots, dir) {
			continue
		}
		return fmt.Errorf("k8s session runner: the session workspace holds the unmanaged repository directory %q — refusing a root discard that would leave it silently intact: %w",
			dir, ErrWorkspaceUnmanagedRepo)
	}
	return nil
}

// discardWorkspaceNonRepoPath discards a validated path that lies outside
// every managed repo: a file the session created at the workspace root, or a
// directory tree below it (the mock's shared contract: non-repo files are
// first-class).
//
// Three guards run before the removal — none of them destructive, and every
// one of them before ANY destructive command:
//
//  1. resolve: the path goes through the same realpath seam reads and writes
//     use, and the RESOLVED path is re-checked for workspace containment and
//     protected state. A symlink the agent planted inside the workspace must
//     not redirect the removal outside /workspace or into the IDE's own
//     state; a path that does not resolve is never removed blind.
//  2. refuse repositories: the target itself is not a repository directory,
//     and it is not a file inside an enclosing repository. git -C on a file
//     fails "Not a directory", so the enclosing check inspects the target's
//     directory: a repository found up the tree is unmanaged, because any
//     managed root enclosing the target would have routed it to the per-repo
//     branch instead of landing here.
//  3. refuse orphan repository directories at or below the target — the
//     targeted twin of the root discard's refusal (plan §4/§6): an rm -rf
//     would otherwise destroy an orphan clone while the discard claimed the
//     workspace was clean.
//
// The removal then rm's the RESOLVED path: rm unlinks; it never follows a
// symlinked path component out of the workspace.
func (s *K8sSession) discardWorkspaceNonRepoPath(ctx context.Context, ns, pod, rel string, roots []string) error {
	abs, err := s.resolveWorkspacePath(ctx, ns, pod, rel, false)
	if err != nil {
		return err
	}
	// A non-repo target must never contain a managed clone. Routing by the
	// lexical path alone would otherwise let rm -rf delete every repository
	// below an ancestor such as "github". Refuse the ancestor explicitly;
	// callers can discard each managed root or the workspace root instead.
	for _, root := range roots {
		if root == abs || strings.HasPrefix(root, abs+"/") {
			return fmt.Errorf("k8s session runner: %q contains managed repository %q — refusing to discard it through a non-repo path: %w",
				rel, root, ErrWorkspaceUnmanagedRepo)
		}
	}
	if _, err := s.workspaceExec(ctx, ns, pod, nil, "git", "-C", abs, "rev-parse", "--git-dir"); err == nil {
		return fmt.Errorf("k8s session runner: %q is an unmanaged repository directory — refusing to discard it: %w",
			abs, ErrWorkspaceUnmanagedRepo)
	} else if !workspaceCommandFailed(err) {
		return fmt.Errorf("k8s session runner: cannot inspect %q in the session workspace: %w", abs, err)
	}
	if parent := workspaceParentPath(abs); parent != "" {
		if _, err := s.workspaceExec(ctx, ns, pod, nil, "git", "-C", parent, "rev-parse", "--git-dir"); err == nil {
			return fmt.Errorf("k8s session runner: %q is inside an unmanaged repository — refusing to discard it: %w",
				rel, ErrWorkspaceUnmanagedRepo)
		} else if !workspaceCommandFailed(err) {
			return fmt.Errorf("k8s session runner: cannot inspect %q in the session workspace: %w", rel, err)
		}
	}
	if err := s.refuseUnmanagedReposAtOrBelow(ctx, ns, pod, abs); err != nil {
		return err
	}
	if _, err := s.workspaceExec(ctx, ns, pod, nil, "rm", "-rf", "--", abs); err != nil {
		return fmt.Errorf("k8s session runner: cannot discard %q in session workspace: %w", rel, err)
	}
	return nil
}

// workspaceParentPath returns the parent directory of an absolute path, or ""
// when the path has no parent directory to inspect.
func workspaceParentPath(abs string) string {
	idx := strings.LastIndex(abs, "/")
	if idx <= 0 {
		return ""
	}
	return abs[:idx]
}

// refuseUnmanagedReposAtOrBelow discovers every repository directory at or
// below abs and refuses with ErrWorkspaceUnmanagedRepo — the targeted-discard
// twin of refuseUnmanagedRepoDirs, run before the removal so an rm -rf can
// never destroy a repository (an unlink orphan, a partial old clone, an
// initialized submodule) while the discard claims success.
//
// Every repository found below the target is refused, with no managed-root
// exemption — the same rule the root scan applies to a nested .git below a
// managed root. By the time this runs, routing has established the target is
// not inside a managed repo (that would have taken the per-repo branch) and
// the ancestor check has established the target contains no managed root, so
// a repository below it is unmanaged by definition. An initialized submodule
// below the target is refused on purpose: git clean -fd does not fully
// discard an initialized submodule's worktree, so skipping it and reporting
// success would leave repository state behind.
func (s *K8sSession) refuseUnmanagedReposAtOrBelow(ctx context.Context, ns, pod, abs string) error {
	out, err := s.workspaceExec(ctx, ns, pod, nil,
		"find", abs, "-name", ".git", "-prune", "-print")
	if err != nil {
		return fmt.Errorf("k8s session runner: cannot discover the repository directories below %q: %w", abs, err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		dir := strings.TrimSpace(line)
		// find reports the .git entry itself; the repository directory is its
		// parent. A hand-built listing may already name the repo directory.
		dir = strings.TrimSuffix(dir, "/.git")
		if dir == "" {
			continue
		}
		return fmt.Errorf("k8s session runner: %q holds the unmanaged repository directory %q — refusing a discard that would destroy it: %w",
			abs, dir, ErrWorkspaceUnmanagedRepo)
	}
	return nil
}

// workspaceLooseFile is one validated non-repo file selected for a root
// discard. The absolute path is the removal operand; rel is retained for
// errors and for the same workspace-relative validation used by listings.
type workspaceLooseFile struct {
	abs string
	rel string
}

// enumerateWorkspaceLooseFiles performs the read-only, bounded half of root
// discard cleanup. It must be called before any reset/checkout/clean/rm: an
// over-bound workspace is refused whole rather than partially discarded.
func (s *K8sSession) enumerateWorkspaceLooseFiles(ctx context.Context, ns, pod string, roots []string) ([]workspaceLooseFile, error) {
	args := []string{"find", workspaceMount, "-type", "f", "-not", "-name", ".git", "-not", "-path", "*/.git/*"}
	for _, root := range roots {
		args = append(args, "-not", "-path", root+"/*")
	}
	out, err := s.workspaceExec(ctx, ns, pod, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("k8s session runner: cannot list the session workspace's non-repo files: %w", err)
	}
	files := make([]workspaceLooseFile, 0)
	for line := range strings.SplitSeq(string(out), "\n") {
		// No trimming beyond the line framing: a file name may legitimately
		// contain spaces, and find emits the path verbatim.
		abs := line
		if abs == "" {
			continue
		}
		rel, ok := workspaceRelPath(abs)
		if !ok {
			// Outside the workspace or protected state: never touched.
			continue
		}
		if _, err := cleanWorkspaceRelPath(rel, false); err != nil {
			continue
		}
		files = append(files, workspaceLooseFile{abs: abs, rel: rel})
		if len(files) > maxWorkspaceDiffUntrackedFiles {
			return nil, fmt.Errorf("k8s session runner: the session workspace has more than %d non-repo files: %w",
				maxWorkspaceDiffUntrackedFiles, ErrWorkspaceTooLarge)
		}
	}
	return files, nil
}

// discardWorkspaceLooseFiles removes the already enumerated non-repo files.
// The managed repos have been reset above; what remains outside them is
// untracked by any git and must be removed by hand.
func (s *K8sSession) discardWorkspaceLooseFiles(ctx context.Context, ns, pod string, files []workspaceLooseFile) error {
	for _, file := range files {
		if _, err := s.workspaceExec(ctx, ns, pod, nil, "rm", "-f", "--", file.abs); err != nil {
			return fmt.Errorf("k8s session runner: cannot discard the non-repo file %q: %w", file.rel, err)
		}
	}
	return nil
}

// sessionWorkspaceDiffMultiRepo renders one diff for the whole workspace:
// every managed repo's tracked changes (patch headers rewritten to
// workspace-relative paths) and untracked files, followed by the non-repo
// files at the workspace root. The index is never mutated — untracked files
// are rendered with git diff --no-index, exactly as the single-repo flow.
func (s *K8sSession) sessionWorkspaceDiffMultiRepo(ctx context.Context, ns, pod string, repos []SessionRepo) (string, error) {
	var diff strings.Builder
	roots := workspaceManagedRepoRoots(repos)
	for i, repo := range repos {
		root, relRoot := roots[i], repo.Path
		tracked, err := s.workspaceGitDiffAt(ctx, ns, pod, root,
			"diff", "--no-color", "--no-ext-diff", "--no-textconv", "HEAD", "--", ".",
		)
		if err != nil {
			code, ok := workspaceExitStatus(err)
			if !ok || code != 128 {
				return "", fmt.Errorf("k8s session runner: cannot diff the repo %q: %w", relRoot, err)
			}
			unborn, probeErr := s.workspaceUnbornHeadAfterDiffFailure(ctx, ns, pod, root)
			if probeErr != nil {
				return "", fmt.Errorf("k8s session runner: cannot inspect HEAD of repo %q: %w", relRoot, probeErr)
			}
			if !unborn {
				return "", fmt.Errorf("k8s session runner: cannot diff the repo %q: %w", relRoot, err)
			}
			// An unborn HEAD has no tracked diff. Continue with the repo's
			// untracked files and the rest of the workspace below.
			tracked = nil
		}
		if len(tracked) > 0 {
			if err := appendWorkspacePatch(&diff, workspaceRepoPatchPaths(string(tracked), relRoot)); err != nil {
				return "", err
			}
		}
		untracked, err := s.workspaceUntrackedFilesAt(ctx, ns, pod, root)
		if err != nil {
			return "", err
		}
		for _, rel := range untracked {
			if err := appendWorkspaceUntrackedPatch(ctx, &diff, s, ns, pod, rel); err != nil {
				return "", err
			}
		}
	}
	// Non-repo files at the workspace root are first-class additions (plan
	// §6): they never vanish from the diff just because no repo owns them.
	loose, err := s.workspaceLooseUntrackedFiles(ctx, ns, pod, roots)
	if err != nil {
		return "", err
	}
	for _, rel := range loose {
		if err := appendWorkspaceUntrackedPatch(ctx, &diff, s, ns, pod, rel); err != nil {
			return "", err
		}
	}
	return diff.String(), nil
}

// appendWorkspaceUntrackedPatch renders one untracked file as a patch and
// appends it, bounded like every other patch. The operand is the file's
// workspace-absolute path: git diff --no-index takes path OPERANDS (not
// pathspecs), and an absolute operand cannot be mistaken for an option.
func appendWorkspaceUntrackedPatch(ctx context.Context, dst *strings.Builder, s *K8sSession, ns, pod, rel string) error {
	patch, err := s.workspaceGitDiff(ctx, ns, pod, "diff", "--no-index", "--no-color",
		"--no-ext-diff", "--no-textconv", "/dev/null", workspaceAbsPath(rel))
	if err != nil {
		return fmt.Errorf("k8s session runner: cannot diff the untracked file %q: %w", rel, err)
	}
	if len(patch) == 0 {
		return nil
	}
	return appendWorkspacePatch(dst, string(patch))
}

// workspaceGitDiffAt runs a diff command scoped to one repo root, with the
// same exit-1 tolerance as workspaceGitDiff (diff(1) semantics: differing
// files are the point of the command).
func (s *K8sSession) workspaceGitDiffAt(ctx context.Context, ns, pod, root string, args ...string) ([]byte, error) {
	out, err := s.workspaceExec(ctx, ns, pod, nil, append([]string{"git", "-C", root}, args...)...)
	if err == nil {
		return out, nil
	}
	if code, ok := workspaceExitStatus(err); ok && code == 1 {
		return out, nil
	}
	return nil, err
}

// workspaceUnbornHeadAfterDiffFailure distinguishes an unborn HEAD from a
// real diff failure. It is called only after git diff returned fatal status
// 128, so healthy diff command sequences remain unchanged. A bare exec/transport
// error is never converted into an empty diff.
func (s *K8sSession) workspaceUnbornHeadAfterDiffFailure(ctx context.Context, ns, pod, root string) (bool, error) {
	_, err := s.workspaceExec(ctx, ns, pod, nil,
		"git", "-C", root, "rev-parse", "--verify", "--quiet", "HEAD")
	if err == nil {
		// HEAD exists: the original diff failure was not an unborn HEAD.
		return false, nil
	}
	if !workspaceCommandFailed(err) {
		return false, err
	}
	code, ok := workspaceExitStatus(err)
	if !ok {
		return false, err
	}
	if code == 1 {
		// rev-parse --verify --quiet uses status 1 for an absent revision.
		return true, nil
	}
	if code != 128 {
		return false, err
	}
	// Some exec wrappers surface an unborn HEAD as fatal 128 rather than
	// status 1. Confirm that this is a Git repository with metadata before
	// tolerating it; a missing/corrupt repository or transport failure still
	// fails the diff.
	if _, dirErr := s.workspaceExec(ctx, ns, pod, nil,
		"git", "-C", root, "rev-parse", "--git-dir"); dirErr == nil {
		return true, nil
	} else if !workspaceCommandFailed(dirErr) {
		return false, dirErr
	}
	return false, err
}

// workspaceUntrackedFilesAt lists one repo's untracked files as
// workspace-relative paths. Protected prefixes are anchored at the workspace
// root: a repository's own .config/git directory is ordinary repo content,
// while nested .git metadata and the workspace-root protected state stay out.
func (s *K8sSession) workspaceUntrackedFilesAt(ctx context.Context, ns, pod, root string) ([]string, error) {
	out, err := s.workspaceExec(ctx, ns, pod, nil,
		"git", "-C", root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("k8s session runner: cannot list the untracked files of repo %q: %w", root, err)
	}
	relRoot, ok := workspaceRelPath(root)
	if !ok {
		return nil, fmt.Errorf("k8s session runner: repo root %q is not inside the session workspace", root)
	}
	paths := make([]string, 0, 16)
	for entry := range bytes.SplitSeq(bytes.TrimRight(out, "\x00"), []byte{'\x00'}) {
		// No trimming: a file name may legitimately begin or end with a space,
		// and the NUL framing already gives the exact name.
		inner := string(entry)
		if inner == "" || inner == workspaceRootRel {
			continue
		}
		workspaceRel := relRoot + "/" + inner
		if workspacePathIsProtectedString(workspaceRel) {
			continue
		}
		if _, err := cleanWorkspaceRelPath(workspaceRel, false); err != nil {
			continue
		}
		paths = append(paths, workspaceRel)
		if len(paths) >= maxWorkspaceDiffUntrackedFiles {
			return nil, fmt.Errorf("k8s session runner: repo %q has more than %d untracked files: %w",
				root, maxWorkspaceDiffUntrackedFiles, ErrWorkspaceTooLarge)
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// workspaceLooseUntrackedFiles lists the untracked files OUTSIDE every managed
// repo. The workspace root carries no repository in multi-repo mode (the
// entrypoint deliberately creates none), so the root's own baseline repo —
// when a legacy image left one — is asked first, and a filesystem scan
// excluding every managed root is the fallback. NUL framing where git answers;
// a scanned path is re-validated before it is ever rendered.
func (s *K8sSession) workspaceLooseUntrackedFiles(ctx context.Context, ns, pod string, roots []string) ([]string, error) {
	out, err := s.workspaceGit(ctx, ns, pod, "ls-files", "--others", "--exclude-standard", "-z")
	if err == nil {
		return parseWorkspaceUntrackedList(out)
	}
	if !workspaceCommandFailed(err) {
		return nil, fmt.Errorf("k8s session runner: cannot list the session workspace's non-repo files: %w", err)
	}
	args := []string{"find", workspaceMount, "-type", "f", "-not", "-name", ".git", "-not", "-path", "*/.git/*"}
	for _, root := range roots {
		args = append(args, "-not", "-path", root+"/*")
	}
	out, err = s.workspaceExec(ctx, ns, pod, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("k8s session runner: cannot list the session workspace's non-repo files: %w", err)
	}
	paths := make([]string, 0, 16)
	for line := range strings.SplitSeq(string(out), "\n") {
		rel, ok := workspaceRelPath(line)
		if !ok {
			continue
		}
		if _, err := cleanWorkspaceRelPath(rel, false); err != nil {
			continue
		}
		paths = append(paths, rel)
		if len(paths) >= maxWorkspaceDiffUntrackedFiles {
			return nil, fmt.Errorf("k8s session runner: the session workspace has more than %d non-repo files: %w",
				maxWorkspaceDiffUntrackedFiles, ErrWorkspaceTooLarge)
		}
	}
	slices.Sort(paths)
	return paths, nil
}

// parseWorkspaceUntrackedList parses NUL-separated `git ls-files --others`
// output into validated workspace-relative paths — the same filters as the
// single-repo listing.
func parseWorkspaceUntrackedList(out []byte) ([]string, error) {
	paths := make([]string, 0, 16)
	for entry := range bytes.SplitSeq(bytes.TrimRight(out, "\x00"), []byte{'\x00'}) {
		rel := string(entry)
		if rel == "" || rel == workspaceRootRel {
			continue
		}
		if workspacePathIsProtectedString(rel) {
			continue
		}
		if _, err := cleanWorkspaceRelPath(rel, false); err != nil {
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

// workspaceRepoPatchPaths rewrites a repo-scoped patch so its file headers
// name workspace-relative paths: git produced the patch inside <root> and
// speaks repo-relative names, while the UI renders one diff for the whole
// workspace (plan §6).
//
// Only header lines OUTSIDE a hunk are rewritten. Inside a hunk a content line
// can legitimately begin with "--- " or "+++ " (a removed line whose content is
// "-- x" is emitted as "--- x"), and rewriting it would corrupt the patch — so
// the "@@ " hunk header switches rewriting off until the next header line.
func workspaceRepoPatchPaths(patch, relRoot string) string {
	if relRoot == "" {
		return patch
	}
	inHunk := false
	lines := strings.Split(patch, "\n")
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			lines[i] = workspaceRepoPatchGitLine(line, relRoot)
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case inHunk:
			// Hunk content: never touched.
		case strings.HasPrefix(line, "rename from "):
			lines[i] = "rename from " + relRoot + "/" + strings.TrimPrefix(line, "rename from ")
		case strings.HasPrefix(line, "rename to "):
			lines[i] = "rename to " + relRoot + "/" + strings.TrimPrefix(line, "rename to ")
		case strings.HasPrefix(line, "--- "):
			lines[i] = workspaceRepoPrefixedSide(line, "--- ", "a/", relRoot)
		case strings.HasPrefix(line, "+++ "):
			lines[i] = workspaceRepoPrefixedSide(line, "+++ ", "b/", relRoot)
		}
	}
	return strings.Join(lines, "\n")
}

// workspaceRepoPatchGitLine prefixes the old and new names of a
// "diff --git a/<old> b/<new>" header with the repo's workspace-relative root.
// Git's own header format is ambiguous for paths containing " b/", so a header
// that does not parse cleanly is passed through untouched rather than
// rewritten into something worse.
func workspaceRepoPatchGitLine(line, relRoot string) string {
	const header = "diff --git "
	rest, ok := strings.CutPrefix(line, header)
	if !ok {
		return line
	}
	rest, ok = strings.CutPrefix(rest, "a/")
	if !ok {
		return line
	}
	sep := strings.Index(rest, " b/")
	if sep < 0 {
		return line
	}
	oldPath, newPath := rest[:sep], rest[sep+len(" b/"):]
	if oldPath == "" || newPath == "" {
		return line
	}
	return header + "a/" + relRoot + "/" + oldPath + " b/" + relRoot + "/" + newPath
}

// workspaceRepoPrefixedSide prefixes one "--- a/<path>" / "+++ b/<path>" side
// of a patch header. The /dev/null side of an added or deleted file does not
// carry the marker and is left as-is.
func workspaceRepoPrefixedSide(line, header, marker, relRoot string) string {
	rest, ok := strings.CutPrefix(line, header+marker)
	if !ok || rest == "" {
		return line
	}
	return header + marker + relRoot + "/" + rest
}
