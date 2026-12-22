package entrypoint_test

// S7/PVC multi-repo clone contract tests for the session entrypoint.
//
// Harness: the SAME style as entrypoint_test.go (execute the real script,
// never a duplicate), extended so the clone section can run without a cluster
// or network: the whole entrypoint.sh minus its final `exec` line is executed
// with /workspace rewritten to a temp directory and a stub `git` first on
// PATH. The stub records every invocation (the scripted-harness log) and
// answers from local fixtures, so clone/reuse/ref decisions are observed the
// same way session_workspace_exec_test.go observes the Kubernetes transport.
//
// Contract pinned here (plan sections 3-4, 6):
//   - manifest env PACWAI_WORKSPACE_REPOS (JSON, metadata only, never a token)
//   - admin allowlist env PACWAI_GIT_ALLOWED_HOSTS (comma-separated exact
//     hosts; empty fails closed; https only; userinfo refused)
//   - target <workspace>/<provider>/<owner>/<repo> with normalized segments
//     (GitLab subgroups included)
//   - atomic clone via a temp directory on the same filesystem + rename;
//     a failed clone removes only its own temp directory
//   - matching normalized origin: reuse without fetch/pull, local changes kept
//   - dirty worktree + ref, origin mismatch, non-repo target: typed failure,
//     never a deletion or reset
//   - the PAT never appears in an argv, a URL, or any file under /workspace;
//     the askpass helper is secretless and removed after use
//   - safe.directory for every clone root lives in GIT_CONFIG_GLOBAL pointed
//     at <workspace>/.config/git/config — visible to pods/exec and the IDE
//   - protected IDE/OpenCode state survives the clone pass untouched

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testPAT is deliberately distinctive: any leak of it into a log line, a URL,
// an argv or a workspace file is unmistakable.
const testPAT = "gpy_PACWAI-ENTRYPOINT-CLONE-LEAK-CHECK-7d1f0a"

const (
	allowedHostsEnv = "PACWAI_GIT_ALLOWED_HOSTS"
	manifestEnv     = "PACWAI_WORKSPACE_REPOS"
	// globalGitConfigRel is the fixed global git-config path the plan pins
	// (section 6): one safe.directory entry per clone root, no wildcard.
	globalGitConfigRel = ".config/git/config"
)

// repoSpec is one entry of the PACWAI_WORKSPACE_REPOS manifest. The wire form
// is the domain's sanitized SessionRepo metadata: id, provider, base_url,
// owner, name and the normalized workspace-relative path — never a token.
type repoSpec struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

// expectedCloneURL is the URL the entrypoint must derive from the manifest
// metadata: <base>/<owner>/<name>.git, the one form every supported provider
// (Gitea/GitHub/GitLab) serves over HTTPS.
func expectedCloneURL(s repoSpec) string {
	return strings.TrimSuffix(s.BaseURL, "/") + "/" + s.Owner + "/" + s.Name + ".git"
}

func manifestJSON(t *testing.T, repos ...repoSpec) string {
	t.Helper()
	raw, err := json.Marshal(repos)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	return string(raw)
}

func githubRepo(name string) repoSpec {
	return repoSpec{
		ID: "rpo_" + name, Provider: "github", BaseURL: "https://git.example.test",
		Owner: "acme", Name: name, Path: "github/acme/" + name,
	}
}

func gitlabRepo(group, name string) repoSpec {
	return repoSpec{
		ID: "rpo_gl_" + name, Provider: "gitlab", BaseURL: "https://gitlab.example.test",
		Owner: group, Name: name, Path: "gitlab/" + group + "/" + name,
	}
}

// entrypointHarness runs the real entrypoint script (minus the final exec of
// the IDE binary, which does not exist here) against a temp /workspace and a
// stub git.
type entrypointHarness struct {
	t         *testing.T
	workspace string
	binDir    string
	logPath   string
	artifact  string

	manifest  string // PACWAI_WORKSPACE_REPOS value; empty omits the env
	allowHost string // PACWAI_GIT_ALLOWED_HOSTS value; empty omits the env
	gitToken  string // PACWAI_GIT_TOKEN value; empty omits the env
	gitRef    string // PACWAI_GIT_REF value; empty omits the env
	failClone bool   // stub git clone exits 128 after creating a partial target
	extraEnv  []string
}

func newEntrypointHarness(t *testing.T) *entrypointHarness {
	t.Helper()
	dir := t.TempDir()
	h := &entrypointHarness{
		t:         t,
		workspace: filepath.Join(dir, "workspace"),
		binDir:    filepath.Join(dir, "bin"),
		logPath:   filepath.Join(dir, "git.log"),
		artifact:  filepath.Join(dir, "artifacts"),
	}
	for _, d := range []string{h.workspace, h.binDir, h.artifact} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}
	if err := os.WriteFile(h.logPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile log: %v", err)
	}
	writeStubGit(t, h.binDir)
	return h
}

// seedRepo pre-creates a repository at the target in the stub-git format: a
// real .git directory whose config carries the origin URL, plus the stub's
// origin and HEAD stores. A file named .pacwai-test-dirty makes the stub report
// a dirty worktree and refuse a checkout that would change refs.
func (h *entrypointHarness) seedRepo(target, originURL string, dirty bool) {
	h.t.Helper()
	h.seedRepoWithRefs(target, originURL, "initial-sha", nil, dirty)
}

// seedRepoWithRefs gives a test explicit control over the only repository
// state the entrypoint's ref contract can observe through the stub: HEAD and
// the refs available for rev-parse --verify.
func (h *entrypointHarness) seedRepoWithRefs(target, originURL, headSHA string, refs map[string]string, dirty bool) {
	h.t.Helper()
	gitDir := filepath.Join(target, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "info"), 0o755); err != nil {
		h.t.Fatalf("MkdirAll(%q): %v", gitDir, err)
	}
	config := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = " + originURL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o600); err != nil {
		h.t.Fatalf("WriteFile origin config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "pacwai-origin"), []byte(originURL+"\n"), 0o600); err != nil {
		h.t.Fatalf("WriteFile origin store: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "pacwai-head"), []byte(headSHA+"\n"), 0o600); err != nil {
		h.t.Fatalf("WriteFile HEAD store: %v", err)
	}
	var refRecords strings.Builder
	for name, sha := range refs {
		refRecords.WriteString(name)
		refRecords.WriteString(" ")
		refRecords.WriteString(sha)
		refRecords.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(gitDir, "pacwai-refs"), []byte(refRecords.String()), 0o600); err != nil {
		h.t.Fatalf("WriteFile ref store: %v", err)
	}
	if err := os.WriteFile(filepath.Join(target, "local.txt"), []byte("local work\n"), 0o600); err != nil {
		h.t.Fatalf("WriteFile local.txt: %v", err)
	}
	if dirty {
		if err := os.WriteFile(filepath.Join(target, ".pacwai-test-dirty"), []byte("x"), 0o600); err != nil {
			h.t.Fatalf("WriteFile dirty marker: %v", err)
		}
	}
}

// seedProtectedFile plants a file under a protected IDE/OpenCode path.
func (h *entrypointHarness) seedProtectedFile(rel, content string) {
	h.t.Helper()
	abs := filepath.Join(h.workspace, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		h.t.Fatalf("MkdirAll(%q): %v", filepath.Dir(abs), err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
		h.t.Fatalf("WriteFile(%q): %v", abs, err)
	}
}

// run executes the transformed entrypoint and returns the process result.
func (h *entrypointHarness) run(probe ...string) (exitErr error, stdout, stderr string) {
	h.t.Helper()

	raw, err := os.ReadFile(entrypointPath)
	if err != nil {
		h.t.Fatalf("ReadFile(%q): %v", entrypointPath, err)
	}
	script := string(raw)
	// Cut the final exec of the IDE server: everything before it is the
	// container's real initialization work and must run for its side effects.
	idx := strings.Index(script, "\nexec /home/.openvscode-server")
	if idx < 0 {
		h.t.Fatalf("entrypoint.sh no longer ends with the openvscode-server exec line")
	}
	script = script[:idx] + "\n"
	if len(probe) > 0 {
		script += "\n" + strings.Join(probe, "\n") + "\n"
	}
	// The only transformation: /workspace becomes this run's temp directory.
	script = strings.ReplaceAll(script, "/workspace", h.workspace)

	scriptPath := filepath.Join(h.artifact, "entrypoint-run.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		h.t.Fatalf("WriteFile(%q): %v", scriptPath, err)
	}

	env := h.childEnvironment()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var outErr, outErrBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, "sh", scriptPath)
	cmd.Dir = h.workspace
	cmd.Env = env
	cmd.Stdout = &outErr
	cmd.Stderr = &outErrBuf
	err = cmd.Run()
	return err, outErr.String(), outErrBuf.String()
}

func (h *entrypointHarness) childEnvironment() []string {
	h.t.Helper()
	// Hermetic: drop anything the developer shell may carry.
	drop := map[string]bool{
		"PACWAI_SESSION_ID": true, "PACWAI_SESSION_PORT": true,
		"PACWAI_PREFERRED_AGENT": true, "PACWAI_GIT_TOKEN": true,
		"PACWAI_GIT_REF": true, "PACWAI_OPENCODE_CONFIG": true,
		"PACWAI_WORKSPACE_REPOS": true, allowedHostsEnv: true,
		"GIT_ASKPASS": true, "GIT_CONFIG_GLOBAL": true,
		"GIT_CONFIG_COUNT": true, "GIT_CONFIG_KEY_0": true, "GIT_CONFIG_VALUE_0": true,
		"PACWAI_TEST_ASKPASS_PROBE": true,
	}
	env := make([]string, 0, len(os.Environ())+8)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if drop[name] {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "PATH="+h.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	env = append(env, "PACWAI_SESSION_ID=ses_clone_test")
	env = append(env, "PACWAI_TEST_GIT_LOG="+h.logPath)
	env = append(env, "PACWAI_TEST_ARTIFACT_DIR="+h.artifact)
	if h.manifest != "" {
		env = append(env, manifestEnv+"="+h.manifest)
	}
	if h.allowHost != "" {
		env = append(env, allowedHostsEnv+"="+h.allowHost)
	}
	if h.gitToken != "" {
		env = append(env, "PACWAI_GIT_TOKEN="+h.gitToken)
	}
	if h.gitRef != "" {
		env = append(env, "PACWAI_GIT_REF="+h.gitRef)
	}
	if h.failClone {
		env = append(env, "PACWAI_TEST_FAIL_CLONE=1")
	}
	env = append(env, h.extraEnv...)
	return env
}

// gitCalls returns one line per stub-git invocation, as the space-joined argv.
func (h *entrypointHarness) gitCalls() []string {
	h.t.Helper()
	raw, err := os.ReadFile(h.logPath)
	if err != nil {
		h.t.Fatalf("ReadFile(%q): %v", h.logPath, err)
	}
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

// cloneCalls returns the argv of every `git clone` the entrypoint issued.
func (h *entrypointHarness) cloneCalls() [][]string {
	h.t.Helper()
	var out [][]string
	for _, call := range h.gitCalls() {
		fields := strings.Fields(call)
		if len(fields) >= 2 && fields[1] == "clone" {
			out = append(out, fields)
		}
	}
	return out
}

// requireNoGitSubcommand fails when the entrypoint ran a subcommand that the
// reuse/refusal contract forbids (fetch, pull, checkout, reset, …).
func (h *entrypointHarness) requireNoGitSubcommand(subs ...string) {
	h.t.Helper()
	for _, call := range h.gitCalls() {
		fields := strings.Fields(call)
		// The subcommand is the first non-flag field after any -C <dir>.
		for i := 1; i < len(fields); i++ {
			if fields[i] == "-C" {
				i += 1
				continue
			}
			if strings.HasPrefix(fields[i], "-") {
				continue
			}
			for _, sub := range subs {
				if fields[i] == sub {
					h.t.Errorf("entrypoint ran a forbidden `git %s`: %q", sub, call)
				}
			}
			break
		}
	}
}

// walkWorkspace reads every file under the workspace (bounded) for leak scans.
func (h *entrypointHarness) walkWorkspace(fn func(rel, content string) bool) {
	h.t.Helper()
	err := filepath.WalkDir(h.workspace, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 1<<20 {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(h.workspace, p)
		if !fn(rel, string(raw)) {
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("walk workspace: %v", err)
	}
}

// TestEntrypointCloneMissingTargetClonesAtomically pins matrix row 1: an
// absent target is cloned into a temp directory on the same filesystem and
// renamed into place — the clone destination is never the final target.
func TestEntrypointCloneMissingTargetClonesAtomically(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"

	err, _, stderr := h.run()
	if err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}

	clones := h.cloneCalls()
	if len(clones) != 1 {
		t.Fatalf("git clone ran %d times (%v), want exactly 1", len(clones), h.gitCalls())
	}
	url, dest := clones[0][len(clones[0])-2], clones[0][len(clones[0])-1]
	if want := expectedCloneURL(repo); url != want {
		t.Errorf("clone URL = %q, want %q", url, want)
	}
	if dest == filepath.Join(h.workspace, repo.Path) {
		t.Errorf("clone destination = %q is the final target; the plan requires a temp directory plus an atomic rename", dest)
	}
	if !strings.HasPrefix(dest, h.workspace) {
		t.Errorf("clone destination %q is not under the workspace (same filesystem as the target)", dest)
	}

	// The renamed result is a usable repository at the canonical target.
	final := filepath.Join(h.workspace, repo.Path)
	origin, err := os.ReadFile(filepath.Join(final, ".git", "pacwai-origin"))
	if err != nil {
		t.Fatalf("final target %q is not a cloned repo: %v", final, err)
	}
	if strings.TrimSpace(string(origin)) != expectedCloneURL(repo) {
		t.Errorf("final origin = %q, want %q", strings.TrimSpace(string(origin)), expectedCloneURL(repo))
	}
	// The temp directory itself must not survive the rename.
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("temp clone directory %q survived the rename (stat: %v)", dest, err)
	}
}

// TestEntrypointFreshCloneChecksOutRequestedRefAfterRename pins plan section
// 4's ref branch for a fresh clone: clone atomically, then change the renamed
// repository to the validated session ref. The stub rejects a checkout unless
// the final target already exists, so this also pins the clone/rename ordering.
func TestEntrypointFreshCloneChecksOutRequestedRefAfterRename(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	h.gitRef = "release/2026"
	final := filepath.Join(h.workspace, repo.Path)

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}

	var checkouts [][]string
	for _, call := range h.gitCalls() {
		fields := strings.Fields(call)
		for i := 1; i < len(fields); i++ {
			if fields[i] == "-C" {
				i += 1
				continue
			}
			if fields[i] == "checkout" {
				checkouts = append(checkouts, fields)
			}
			break
		}
	}
	if len(checkouts) != 1 {
		t.Fatalf("fresh clone ran %d checkouts, want exactly 1: %v", len(checkouts), h.gitCalls())
	}
	wantCwd := "-C " + final
	if !strings.Contains(strings.Join(checkouts[0], " "), wantCwd) {
		t.Errorf("checkout ran outside the renamed target: %q", strings.Join(checkouts[0], " "))
	}
	if checkouts[0][len(checkouts[0])-1] != h.gitRef {
		t.Errorf("checkout ref = %q, want %q", checkouts[0][len(checkouts[0])-1], h.gitRef)
	}

	head, err := os.ReadFile(filepath.Join(final, ".git", "pacwai-head"))
	if err != nil {
		t.Fatalf("read checked-out HEAD store: %v", err)
	}
	if got := strings.TrimSpace(string(head)); got != h.gitRef+"-sha" {
		t.Errorf("HEAD after fresh clone = %q, want %q", got, h.gitRef+"-sha")
	}
}

// TestEntrypointRepoManifestDoesNotInitializeOuterWorkspace pins the repo
// manifest boundary: linked repositories own their Git state. An outer
// /workspace repository would let a nested non-repository path be treated as
// part of a Git worktree instead of remaining an explicit non-repo file.
func TestEntrypointRepoManifestDoesNotInitializeOuterWorkspace(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}
	h.requireNoGitSubcommand("init")
	if _, err := os.Stat(filepath.Join(h.workspace, ".git")); !os.IsNotExist(err) {
		t.Errorf("repo-linked session created an outer workspace Git repository: %v", err)
	}
}

// TestEntrypointRepolessSessionKeepsHistoricalOuterBaseline is the companion
// non-regression test for the previous case: sessions without repo links keep
// the legacy outer /workspace baseline.
func TestEntrypointRepolessSessionKeepsHistoricalOuterBaseline(t *testing.T) {
	h := newEntrypointHarness(t)

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(h.workspace, ".git")); err != nil {
		t.Errorf("repo-less session lost its historical outer baseline: %v", err)
	}
}

// TestEntrypointCloneEmptyTargetClones pins the other half of row 1: an
// existing but EMPTY target is treated as absent — it is replaced by the
// atomic clone, never refused and never merged into.
func TestEntrypointCloneEmptyTargetClones(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	final := filepath.Join(h.workspace, repo.Path)
	if err := os.MkdirAll(final, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", final, err)
	}

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}
	if len(h.cloneCalls()) != 1 {
		t.Fatalf("git clone ran %v, want exactly 1 for an empty target", h.gitCalls())
	}
	if _, err := os.Stat(filepath.Join(final, ".git", "pacwai-origin")); err != nil {
		t.Errorf("empty target was not replaced by the clone: %v", err)
	}
}

// TestEntrypointCloneMatchingOriginReusesWithoutFetch pins row 2: a target
// whose normalized origin matches the manifest URL is reused — no fetch, no
// pull, no checkout, and the local work (tracked edits and the dirty marker)
// survives. The reused root must also be registered for exec-visible git
// (GIT_CONFIG_GLOBAL), otherwise the IDE terminal cannot operate on it.
func TestEntrypointCloneMatchingOriginReusesWithoutFetch(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	target := filepath.Join(h.workspace, repo.Path)
	h.seedRepo(target, expectedCloneURL(repo), true)

	probe := `printf 'GIT_CONFIG_GLOBAL=%s\n' "${GIT_CONFIG_GLOBAL-}"`
	err, stdout, stderr := h.run(probe)
	if err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}
	if len(h.cloneCalls()) != 0 {
		t.Errorf("a matching-origin repo was re-cloned: %v", h.gitCalls())
	}
	h.requireNoGitSubcommand("fetch", "pull", "checkout", "switch", "reset", "clean")

	// Local changes preserved.
	if _, err := os.Stat(filepath.Join(target, "local.txt")); err != nil {
		t.Errorf("local work was destroyed by the reuse pass: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, ".pacwai-test-dirty")); err != nil {
		t.Errorf("dirty marker was destroyed by the reuse pass: %v", err)
	}

	// Reuse must still register the root for pods/exec and the IDE terminal.
	// Checked through the exported GIT_CONFIG_GLOBAL the plan pins.
	if !strings.Contains(stdout, "GIT_CONFIG_GLOBAL="+filepath.Join(h.workspace, globalGitConfigRel)) {
		t.Errorf("GIT_CONFIG_GLOBAL export = %q, want %q", stdout, filepath.Join(h.workspace, globalGitConfigRel))
	}
}

// TestEntrypointMatchingHeadReusesDirtyWorktree pins the precedence in plan
// section 4: HEAD equality means there is no checkout to perform, so an
// otherwise-dirty worktree is preserved rather than refused.
func TestEntrypointMatchingHeadReusesDirtyWorktree(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	headSHA := "1111111111111111111111111111111111111111"
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	h.gitRef = "release/2026"
	target := filepath.Join(h.workspace, repo.Path)
	h.seedRepoWithRefs(
		target,
		expectedCloneURL(repo),
		headSHA,
		map[string]string{"release/2026": headSHA},
		true,
	)

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("matching HEAD was not reused despite the dirty worktree: %v\nstderr: %s", err, stderr)
	}
	h.requireNoGitSubcommand("checkout", "switch", "reset", "clean", "fetch", "pull")
	for _, name := range []string{"local.txt", ".pacwai-test-dirty"} {
		if _, err := os.Stat(filepath.Join(target, name)); err != nil {
			t.Errorf("matching-HEAD reuse changed %q: %v", name, err)
		}
	}
}

// TestEntrypointCloneDirtyRefRefusal pins row 3's failure branch: when a
// session ref differs from HEAD, a dirty worktree must be refused with a typed
// error instead of forcing — no checkout, no reset, changes intact.
func TestEntrypointCloneDirtyRefRefusal(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	h.gitRef = "release/2026"
	target := filepath.Join(h.workspace, repo.Path)
	h.seedRepoWithRefs(
		target,
		expectedCloneURL(repo),
		"1111111111111111111111111111111111111111",
		map[string]string{"release/2026": "2222222222222222222222222222222222222222"},
		true,
	)

	err, _, stderr := h.run()
	if err == nil {
		t.Fatal("entrypoint succeeded with a dirty worktree and a session ref that needs checkout; want a typed refusal")
	}
	if !strings.Contains(stderr, "git-dirty-ref") {
		t.Errorf("dirty-ref refusal = %q, want the typed git-dirty-ref diagnostic", stderr)
	}
	if stderr == "" {
		t.Error("refusal produced no diagnostic on stderr")
	}
	h.requireNoGitSubcommand("checkout", "switch", "reset", "clean", "fetch", "pull")
	if _, err := os.Stat(filepath.Join(target, "local.txt")); err != nil {
		t.Errorf("local work was destroyed by the refused checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, ".pacwai-test-dirty")); err != nil {
		t.Errorf("the dirty worktree marker vanished; the refusal did not happen before any mutation: %v", err)
	}
}

// TestEntrypointCloneConflictRefusals pins row 4: a non-empty target that is
// not a valid git repo, or whose origin differs from the manifest, is a typed
// conflict — never a deletion or a reset. The pre-existing content is the
// observable: it must survive untouched.
func TestEntrypointCloneConflictRefusals(t *testing.T) {
	t.Run("origin mismatch", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := githubRepo("atlas")
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "git.example.test"
		target := filepath.Join(h.workspace, repo.Path)
		h.seedRepo(target, "https://other.example.test/acme/atlas.git", false)

		err, _, _ := h.run()
		if err == nil {
			t.Fatal("entrypoint accepted a repo whose origin differs from the manifest")
		}
		h.requireNoGitSubcommand("fetch", "pull", "checkout", "reset", "clean", "clone")
		raw, err := os.ReadFile(filepath.Join(target, "local.txt"))
		if err != nil || string(raw) != "local work\n" {
			t.Errorf("mismatched target content = (%q, %v), want it preserved untouched", raw, err)
		}
	})

	t.Run("non-repo target", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := githubRepo("atlas")
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "git.example.test"
		target := filepath.Join(h.workspace, repo.Path)
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		stray := "user data that must survive\n"
		if err := os.WriteFile(filepath.Join(target, "stray.txt"), []byte(stray), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		err, _, _ := h.run()
		if err == nil {
			t.Fatal("entrypoint accepted a non-empty non-repo target")
		}
		h.requireNoGitSubcommand("clone", "reset", "clean")
		raw, err := os.ReadFile(filepath.Join(target, "stray.txt"))
		if err != nil || string(raw) != stray {
			t.Errorf("non-repo target content = (%q, %v), want it preserved untouched", raw, err)
		}
	})
}

// TestEntrypointCloneFailureRemovesOnlyItsTemp pins the cleanup rule: a
// failed clone (network) removes exactly the temp directory that clone
// created; the final target is never created, and an unrelated already-
// reused repo keeps its local work.
func TestEntrypointCloneFailureRemovesOnlyItsTemp(t *testing.T) {
	h := newEntrypointHarness(t)
	keep := githubRepo("keep")
	fail := repoSpec{
		ID: "rpo_fail", Provider: "github", BaseURL: "https://git.example.test",
		Owner: "acme", Name: "doomed", Path: "github/acme/doomed",
	}
	h.manifest = manifestJSON(t, keep, fail)
	h.allowHost = "git.example.test"
	h.failClone = true
	// The keep repo already exists and matches: its local work must survive.
	keepTarget := filepath.Join(h.workspace, keep.Path)
	h.seedRepo(keepTarget, expectedCloneURL(keep), false)

	err, _, stderr := h.run()
	if err == nil {
		t.Fatal("entrypoint succeeded despite the failed clone")
	}
	if strings.Contains(stderr, testPAT) {
		t.Error("stderr leaks the PAT")
	}

	// The partial clone the stub left behind is gone.
	partial, err := os.ReadFile(filepath.Join(h.artifact, "partial-clone-path"))
	if err != nil {
		t.Fatalf("stub did not record the partial clone path: %v", err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(partial))); !os.IsNotExist(err) {
		t.Errorf("partial temp clone %q survived the failure (stat: %v)", strings.TrimSpace(string(partial)), err)
	}
	// The failed repo's final target was never created.
	if _, err := os.Stat(filepath.Join(h.workspace, fail.Path)); !os.IsNotExist(err) {
		t.Errorf("failed clone left a target behind at %q (stat: %v)", fail.Path, err)
	}
	// The unrelated reused repo is untouched.
	if raw, err := os.ReadFile(filepath.Join(keepTarget, "local.txt")); err != nil || string(raw) != "local work\n" {
		t.Errorf("unrelated repo content = (%q, %v), want preserved", raw, err)
	}
}

// TestEntrypointCloneHTTPSAndAllowlist pins the security gate (plan section
// 3): HTTPS only, exact-host allowlist, fail-closed when unset, userinfo
// refused — and a refusal happens BEFORE any clone command runs.
func TestEntrypointCloneHTTPSAndAllowlist(t *testing.T) {
	cases := []struct {
		name      string
		baseURL   string
		allowHost string
		wantClone bool
	}{
		{"https allowlisted clones", "https://git.example.test", "git.example.test", true},
		{"http scheme refused", "http://git.example.test", "git.example.test", false},
		{"host not allowlisted", "https://git.example.test", "other.example.test", false},
		{"empty allowlist fails closed", "https://git.example.test", "", false},
		{"userinfo refused", "https://user:pass@git.example.test", "git.example.test", false},
		{"host:port must match exactly", "https://git.example.test:8443", "git.example.test", false},
		{"port allowlisted explicitly", "https://git.example.test:8443", "git.example.test:8443", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newEntrypointHarness(t)
			repo := githubRepo("atlas")
			repo.BaseURL = tc.baseURL
			h.manifest = manifestJSON(t, repo)
			h.allowHost = tc.allowHost

			err, _, stderr := h.run()
			if tc.wantClone {
				if err != nil {
					t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
				}
				if len(h.cloneCalls()) != 1 {
					t.Errorf("git clone ran %v, want exactly 1", h.gitCalls())
				}
				return
			}
			if err == nil {
				t.Fatal("entrypoint accepted a URL the allowlist must refuse")
			}
			if len(h.cloneCalls()) != 0 {
				t.Errorf("a refused URL still ran git clone: %v", h.gitCalls())
			}
			if strings.Contains(stderr, testPAT) || strings.Contains(stderr, "user:pass") {
				t.Errorf("refusal diagnostic leaks a credential: %q", stderr)
			}
		})
	}
}

// TestEntrypointCloneNestedGitLabPath pins the target layout for GitLab
// subgroups (owner=group/subgroup): the target is the normalized
// provider/owner/name path, and a manifest path that tries to traverse out of
// the workspace is refused before any clone.
func TestEntrypointCloneNestedGitLabPath(t *testing.T) {
	t.Run("subgroup target", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := gitlabRepo("group/subgroup", "tool")
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "gitlab.example.test"

		if err, _, stderr := h.run(); err != nil {
			t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
		}
		clones := h.cloneCalls()
		if len(clones) != 1 {
			t.Fatalf("git clone ran %v, want exactly 1", h.gitCalls())
		}
		url := clones[0][len(clones[0])-2]
		dest := clones[0][len(clones[0])-1]
		wantURL := expectedCloneURL(repo)
		want := filepath.Join(h.workspace, "gitlab", "group", "subgroup", "tool")
		if url != wantURL {
			t.Errorf("clone URL = %q, want %q", url, wantURL)
		}
		if got := filepath.Clean(filepath.Join(h.workspace, repo.Path)); got != want {
			t.Errorf("normalized nested repo path = %q, want %q", got, want)
		}
		// The atomic contract applies to subgroup targets too: git clone must
		// target a same-filesystem temp directory, never the final path directly.
		if dest == want {
			t.Errorf("clone destination = %q is the final target; the plan requires a temp directory plus an atomic rename", dest)
		}
		if !strings.HasPrefix(dest, h.workspace) {
			t.Errorf("clone destination %q is not under the workspace (same filesystem as the target)", dest)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Errorf("temp clone directory %q survived the rename (stat: %v)", dest, err)
		}
		origin, err := os.ReadFile(filepath.Join(want, ".git", "pacwai-origin"))
		if err != nil {
			t.Fatalf("final nested target %q is not a cloned repo: %v", want, err)
		}
		if strings.TrimSpace(string(origin)) != wantURL {
			t.Errorf("final origin = %q, want %q", strings.TrimSpace(string(origin)), wantURL)
		}
	})

	t.Run("traversal path refused", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := githubRepo("atlas")
		repo.Path = "../escape"
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "git.example.test"

		if err, _, _ := h.run(); err == nil {
			t.Fatal("entrypoint accepted a manifest path traversing out of the workspace")
		}
		if len(h.cloneCalls()) != 0 {
			t.Errorf("a traversal path still ran git clone: %v", h.gitCalls())
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(h.workspace), "escape")); !os.IsNotExist(err) {
			t.Errorf("something was created outside the workspace (stat: %v)", err)
		}
	})
}

// TestEntrypointCloneNeverWritesPAT pins the credential contract (plan
// section 3): the PAT reaches the clone only through the clone process
// environment via a secretless askpass helper. It must appear in NO argv, NO
// URL, NO file under /workspace (including .git/config and the global git
// config), and the askpass helper must be removed after use.
func TestEntrypointCloneNeverWritesPAT(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"
	h.gitToken = testPAT

	err, stdout, stderr := h.run()
	if err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}

	// 1. No argv (every recorded git invocation) contains the PAT.
	for _, call := range h.gitCalls() {
		if strings.Contains(call, testPAT) {
			t.Errorf("git invocation contains the PAT: %q", call)
		}
	}
	// 2. No clone URL carries credentials.
	for _, call := range h.cloneCalls() {
		url := call[len(call)-2]
		if strings.Contains(url, "@") || strings.Contains(url, testPAT) {
			t.Errorf("clone URL carries credentials: %q", url)
		}
	}
	// 3. No file under the workspace (including .git/config and the global
	// git config) contains the PAT.
	h.walkWorkspace(func(rel, content string) bool {
		if strings.Contains(content, testPAT) {
			t.Errorf("workspace file %q contains the PAT", rel)
			return false
		}
		return true
	})
	// 4. The askpass helper the stub observed during clone is secretless…
	snapshots, _ := filepath.Glob(filepath.Join(h.artifact, "askpass.*"))
	if len(snapshots) == 0 {
		t.Error("clone ran without GIT_ASKPASS pointing at a helper script; the plan requires a tokenless askpass")
	}
	for _, snap := range snapshots {
		raw, err := os.ReadFile(snap)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", snap, err)
		}
		if strings.Contains(string(raw), testPAT) {
			t.Errorf("askpass helper %q embeds the PAT as a literal; it must read it from the process environment", snap)
		}
	}
	// 5. …and is removed after use: nothing askpass-shaped survives anywhere
	// under the workspace.
	h.walkWorkspace(func(rel, content string) bool {
		if strings.Contains(strings.ToLower(rel), "askpass") {
			t.Errorf("askpass helper file %q survived under the workspace", rel)
			return false
		}
		return true
	})
	// 6. The PAT is not echoed into stdout/stderr.
	if strings.Contains(stdout, testPAT) || strings.Contains(stderr, testPAT) {
		t.Error("entrypoint output leaks the PAT")
	}
}

// TestEntrypointGitAskpassBindsTokenToExactHost pins the updated plan
// requirement: the GIT_ASKPASS helper may authenticate only the exact host in
// PACWAI_GIT_ALLOWED_HOSTS. In particular, a password prompt generated for a
// cross-host redirect must never receive the PAT, even though the initial URL
// is allowlisted.
//
// The local stub harness simulates the two askpass prompts Git/libcurl would
// issue; it does not perform a real HTTP redirect. This keeps the test hermetic
// while still exercising the real entrypoint-created helper with real prompts.
func TestEntrypointGitAskpassBindsTokenToExactHost(t *testing.T) {
	t.Run("exact allowlisted host authenticates", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := githubRepo("atlas")
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "git.example.test"
		h.gitToken = testPAT
		h.extraEnv = []string{"PACWAI_TEST_ASKPASS_PROBE=allowlisted-auth"}

		if err, _, stderr := h.run(); err != nil {
			t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
		}

		events := h.askpassProbeEvents()
		if !strings.Contains(events, "allowlisted-host git.example.test\n") {
			t.Errorf("askpass probe did not target the exact allowlisted host:\n%s", events)
		}
		if !strings.Contains(events, "allowlisted-token disclosed\n") {
			t.Errorf("exact allowlisted host was not authenticated:\n%s", events)
		}
		if len(h.cloneCalls()) != 1 {
			t.Errorf("git clone ran %v, want exactly 1", h.gitCalls())
		}
	})

	t.Run("foreign redirect host receives no token", func(t *testing.T) {
		h := newEntrypointHarness(t)
		repo := githubRepo("atlas")
		h.manifest = manifestJSON(t, repo)
		h.allowHost = "git.example.test"
		h.gitToken = testPAT
		h.extraEnv = []string{"PACWAI_TEST_ASKPASS_PROBE=foreign-redirect"}

		err, stdout, stderr := h.run()
		if err == nil {
			t.Fatal("entrypoint succeeded after a foreign-host redirect credential prompt; want the clone refused")
		}

		events := h.askpassProbeEvents()
		if !strings.Contains(events, "allowlisted-host git.example.test\n") {
			t.Errorf("askpass probe did not first target the exact allowlisted host:\n%s", events)
		}
		if !strings.Contains(events, "allowlisted-token disclosed\n") {
			t.Errorf("allowlisted host was not authenticated before the redirect prompt:\n%s", events)
		}
		if !strings.Contains(events, "redirect-host git.example.test.evil.test\n") {
			t.Errorf("askpass probe did not include a cross-host redirect prompt:\n%s", events)
		}
		if strings.Contains(events, "redirect-token disclosed\n") {
			t.Errorf("GIT_ASKPASS disclosed the PAT to a non-allowlisted redirect host:\n%s", events)
		}
		if !strings.Contains(events, "redirect-token withheld\n") {
			t.Errorf("GIT_ASKPASS did not withhold the PAT from the foreign redirect host:\n%s", events)
		}
		if strings.Contains(events, testPAT) || strings.Contains(stderr, testPAT) || strings.Contains(stdout, testPAT) {
			t.Fatal("the PAT appeared in probe output or entrypoint diagnostics")
		}
		for _, call := range h.gitCalls() {
			if strings.Contains(call, testPAT) {
				t.Errorf("git invocation contains the PAT: %q", call)
			}
		}
		if _, err := os.Stat(filepath.Join(h.workspace, repo.Path)); !os.IsNotExist(err) {
			t.Errorf("refused cross-host clone left a target behind (stat: %v)", err)
		}
	})
}

// askpassProbeEvents reads the classification-only events written by the stub.
// The stub records disclosed/withheld, never the PAT itself.
func (h *entrypointHarness) askpassProbeEvents() string {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.artifact, "askpass-events"))
	if err != nil {
		h.t.Fatalf("stub did not record GIT_ASKPASS probe events: %v", err)
	}
	return string(raw)
}

// TestEntrypointCloneSafeDirectoryPerRoot pins the exec-visible git trust
// (plan section 6): a global git config at the fixed protected path
// <workspace>/.config/git/config, exported through GIT_CONFIG_GLOBAL, with
// one safe.directory entry per clone root and never a wildcard.
func TestEntrypointCloneSafeDirectoryPerRoot(t *testing.T) {
	h := newEntrypointHarness(t)
	a := githubRepo("atlas")
	b := gitlabRepo("group/subgroup", "tool")
	h.manifest = manifestJSON(t, a, b)
	h.allowHost = "git.example.test,gitlab.example.test"

	probe := `printf 'GIT_CONFIG_GLOBAL=%s\n' "${GIT_CONFIG_GLOBAL-}"`
	if err, _, stderr := h.run(probe); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}

	cfgPath := filepath.Join(h.workspace, globalGitConfigRel)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("global git config %q missing: %v", cfgPath, err)
	}
	cfg := string(raw)
	for _, root := range []string{
		filepath.Join(h.workspace, a.Path),
		filepath.Join(h.workspace, b.Path),
	} {
		if !strings.Contains(cfg, root) {
			t.Errorf("global git config has no safe.directory entry for clone root %q:\n%s", root, cfg)
		}
	}
	if strings.Contains(cfg, "*") {
		t.Errorf("global git config grants safe.directory=* (the plan forbids it):\n%s", cfg)
	}
	if strings.Contains(cfg, testPAT) {
		t.Error("global git config contains the PAT")
	}
}

// TestEntrypointClonePreservesProtectedState pins that the whole clone pass
// leaves the IDE/OpenCode protected state byte-for-byte intact.
func TestEntrypointClonePreservesProtectedState(t *testing.T) {
	h := newEntrypointHarness(t)
	repo := githubRepo("atlas")
	h.manifest = manifestJSON(t, repo)
	h.allowHost = "git.example.test"

	protected := map[string]string{
		".config/opencode/cli.json":           `{"custom":true}`,
		".vscode-server/extensions/ext.js":    "// extension\n",
		".openvscode-server-data/state.vscdb": "state\n",
		".local/share/opencode/auth.json":     "{}\n",
		".cache/opencode/cache.db":            "cache\n",
		".tmp/keep-me":                        "tmp\n",
	}
	for rel, content := range protected {
		h.seedProtectedFile(rel, content)
	}

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}
	for rel, want := range protected {
		got, err := os.ReadFile(filepath.Join(h.workspace, rel))
		if err != nil {
			t.Errorf("protected file %q disappeared: %v", rel, err)
			continue
		}
		if string(got) != want {
			t.Errorf("protected file %q = %q, want %q", rel, got, want)
		}
	}
}

// stubGitScript is the stub `git` the harness places first on PATH. It logs
// every invocation and simulates only the subcommands the entrypoint may
// issue; unknown subcommands succeed (and are logged, so assertions see them).
const stubGitScript = `#!/bin/sh
log="$PACWAI_TEST_GIT_LOG"
printf 'git' >> "$log"
for a in "$@"; do printf ' %s' "$a" >> "$log"; done
printf '\n' >> "$log"

# Strip a leading -C <dir>; the working directory of the git call.
cdir="."
while [ $# -gt 0 ]; do
  case "$1" in
    -C) cdir="$2"; shift 2 ;;
    *) break ;;
  esac
done
cmd="${1:-}"

pacwai_stub_resolve_ref() {
  pacwai_lookup_ref=$1
  case "$pacwai_lookup_ref" in
    *'^{commit}') pacwai_lookup_ref=${pacwai_lookup_ref%'^{commit}'} ;;
  esac
  if [ -f "$cdir/.git/pacwai-refs" ]; then
    while read -r pacwai_ref_name pacwai_ref_sha; do
      if [ "$pacwai_ref_name" = "$pacwai_lookup_ref" ]; then
        printf '%s\n' "$pacwai_ref_sha"
        return 0
      fi
    done < "$cdir/.git/pacwai-refs"
  fi
  echo "fatal: ambiguous ref '$pacwai_lookup_ref'" >&2
  return 1
}

case "$cmd" in
  clone)
    # The log above records the full invocation for contract assertions. Shift
    # the literal subcommand before extracting clone arguments so a standard
    # 'git clone URL DEST' is not misparsed as 'url=clone', 'target=URL'.
    shift
    url=""
    target=""
    for a in "$@"; do
      case "$a" in
        -*) continue ;;
        *)
          if [ -z "$url" ]; then url="$a"; else target="$a"; fi
          ;;
      esac
    done
    if [ -n "${PACWAI_TEST_FAIL_CLONE:-}" ]; then
      # Simulate a network failure AFTER git created the target directory.
      mkdir -p "$target"
      printf '%s\n' "$target" > "$PACWAI_TEST_ARTIFACT_DIR/partial-clone-path"
      echo "fatal: unable to access $url" >&2
      exit 128
    fi
    if [ -n "${GIT_ASKPASS:-}" ] && [ -f "${GIT_ASKPASS}" ]; then
      n=0
      for f in "$PACWAI_TEST_ARTIFACT_DIR"/askpass.*; do
        [ -e "$f" ] && n=$((n+1))
      done
      cp "$GIT_ASKPASS" "$PACWAI_TEST_ARTIFACT_DIR/askpass.$n"

      # Optional probe: invoke the real entrypoint-created GIT_ASKPASS with
      # the password prompts Git would issue for the clone host and (for the
      # redirect case) a foreign host. Record only a disclosed/withheld
      # classification so a helper bug cannot put the PAT in the event log.
      case "${PACWAI_TEST_ASKPASS_PROBE:-}" in
        allowlisted-auth|foreign-redirect)
          pacwai_events="$PACWAI_TEST_ARTIFACT_DIR/askpass-events"
          : > "$pacwai_events"
          pacwai_url_hostport=${url#*://}
          pacwai_url_hostport=${pacwai_url_hostport%%/*}
          pacwai_allow_prompt="Password for '$url':"
          pacwai_allow_response=$("$GIT_ASKPASS" "$pacwai_allow_prompt" 2>/dev/null) || pacwai_allow_response=
          if [ -n "${PACWAI_GIT_TOKEN:-}" ] && [ "$pacwai_allow_response" = "${PACWAI_GIT_TOKEN:-}" ]; then
            pacwai_allow_token=disclosed
          else
            pacwai_allow_token=withheld
          fi
          printf 'allowlisted-host %s\n' "$pacwai_url_hostport" >> "$pacwai_events"
          printf 'allowlisted-token %s\n' "$pacwai_allow_token" >> "$pacwai_events"

          if [ "$PACWAI_TEST_ASKPASS_PROBE" = "foreign-redirect" ]; then
            pacwai_redirect_host=git.example.test.evil.test
            pacwai_redirect_url="https://$pacwai_redirect_host/acme/atlas.git"
            pacwai_redirect_prompt="Password for '$pacwai_redirect_url':"
            pacwai_redirect_response=$("$GIT_ASKPASS" "$pacwai_redirect_prompt" 2>/dev/null) || pacwai_redirect_response=
            if [ -n "${PACWAI_GIT_TOKEN:-}" ] && [ "$pacwai_redirect_response" = "${PACWAI_GIT_TOKEN:-}" ]; then
              pacwai_redirect_token=disclosed
            else
              pacwai_redirect_token=withheld
            fi
            printf 'redirect-host %s\n' "$pacwai_redirect_host" >> "$pacwai_events"
            printf 'redirect-token %s\n' "$pacwai_redirect_token" >> "$pacwai_events"
            if [ "$pacwai_redirect_token" = "disclosed" ]; then
              echo 'fatal: GIT_ASKPASS disclosed the token to a non-allowlisted redirect host' >&2
              exit 128
            fi
            echo 'fatal: cross-host redirect credential request refused' >&2
            exit 128
          fi

          if [ "$pacwai_allow_token" != "disclosed" ]; then
            echo 'fatal: GIT_ASKPASS did not authenticate the exact allowlisted host' >&2
            exit 128
          fi
          ;;
      esac
    fi
    mkdir -p "$target/.git/info"
    printf '[core]\n\trepositoryformatversion = 0\n[remote "origin"]\n\turl = %s\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n' "$url" > "$target/.git/config"
    printf '%s\n' "$url" > "$target/.git/pacwai-origin"
    printf '%s\n' 'clone-head' > "$target/.git/pacwai-head"
    : > "$target/.git/pacwai-refs"
    if [ -n "${PACWAI_GIT_REF:-}" ]; then
      printf '%s %s\n' "$PACWAI_GIT_REF" "${PACWAI_GIT_REF}-sha" >> "$target/.git/pacwai-refs"
    fi
    exit 0
    ;;
  remote)
    # git remote get-url origin
    if [ -f "$cdir/.git/pacwai-origin" ]; then
      cat "$cdir/.git/pacwai-origin"
      exit 0
    fi
    exit 1
    ;;
  config)
    case "$*" in
      *"--get remote.origin.url"*)
        if [ -f "$cdir/.git/pacwai-origin" ]; then
          cat "$cdir/.git/pacwai-origin"
          exit 0
        fi
        exit 1
        ;;
      *)
        exit 0
        ;;
    esac
    ;;
  rev-parse)
    if [ ! -d "$cdir/.git" ]; then
      exit 128
    fi
    case "$*" in
      *--git-dir*)
        echo ".git"
        exit 0
        ;;
    esac
    pacwai_verify=0
    pacwai_revspec=
    for a in "$@"; do
      case "$a" in
        --verify) pacwai_verify=1 ;;
        *)
          if [ "$pacwai_verify" = 1 ] && [ -z "$pacwai_revspec" ]; then
            pacwai_revspec="$a"
          fi
          ;;
      esac
    done
    if [ "$pacwai_revspec" = HEAD ]; then
      if [ -f "$cdir/.git/pacwai-head" ]; then
        cat "$cdir/.git/pacwai-head"
        exit 0
      fi
      exit 1
    fi
    pacwai_stub_resolve_ref "$pacwai_revspec"
    ;;
  status)
    if [ -e "$cdir/.pacwai-test-dirty" ]; then
      echo ' M local.txt'
      exit 0
    fi
    exit 0
    ;;
  checkout|switch)
    if [ ! -f "$cdir/.git/pacwai-origin" ]; then
      echo "fatal: checkout target is not a cloned repository" >&2
      exit 128
    fi
    if [ -e "$cdir/.pacwai-test-dirty" ]; then
      echo "fatal: you have unstaged changes; checkout would overwrite them" >&2
      exit 1
    fi
    shift
    pacwai_checkout_ref=
    for a in "$@"; do
      case "$a" in
        -*) ;;
        *) pacwai_checkout_ref="$a" ;;
      esac
    done
    pacwai_checkout_sha=$(pacwai_stub_resolve_ref "$pacwai_checkout_ref") || exit $?
    printf '%s\n' "$pacwai_checkout_sha" > "$cdir/.git/pacwai-head"
    ;;
  init)
    target="."
    for a in "$@"; do
      case "$a" in
        -*) continue ;;
        *) target="$a" ;;
      esac
    done
    mkdir -p "$target/.git/info"
    touch "$target/.git/info/exclude"
    exit 0
    ;;
  fetch|pull|reset|clean|restore|add|commit|push)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`

func writeStubGit(t *testing.T, binDir string) {
	t.Helper()
	path := filepath.Join(binDir, "git")
	if err := os.WriteFile(path, []byte(stubGitScript), 0o755); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}
