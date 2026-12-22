package entrypoint_test

// S11b baseline-protection tests for the reviewer finding:
// GIT_CONFIG_GLOBAL=/workspace/.config/git/config is entrypoint-managed
// protected state. The repo-less session's outer baseline must keep it
//   (a) out of the baseline commit — "not committed as baseline noise", and
//   (b) out of reach of the runner's discard step (`git clean -fd`,
//       deliberately without -x) — "not removed by git clean/discard".
// The outer .git/info/exclude list is the entrypoint-side mechanism that
// delivers both: an excluded file is never staged by `git add -A` and is
// skipped by `git clean -fd` (no -x).
//
// These tests run the REAL entrypoint against a temp workspace:
//   - TestEntrypointRepolessBaselineExcludesGlobalGitConfig uses the existing
//     stub-git harness (the exclude file is written by the entrypoint's own
//     shell loop, independent of the git stub), and
//   - TestEntrypointRepolessBaselineKeepsGlobalGitConfigOutOfCommitAndClean
//     uses the REAL git binary, so the baseline commit and `git clean -fd`
//     are real Git objects.
//
// Repo-linked sessions are deliberately NOT covered here: they must not
// create an outer /workspace repository at all (pinned by
// TestEntrypointRepoManifestDoesNotInitializeOuterWorkspace), so there is no
// outer exclude to protect — the global config lives outside every clone and
// the per-repo discard flow is scoped to repo roots, out of its reach.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// globalGitConfigExcludePattern is the exact exclude line the outer baseline
// must append for the global git config. It follows the list's established
// directory-pattern convention (cf. /.config/opencode/, /.tmp/).
const globalGitConfigExcludePattern = "/.config/git/"

// TestEntrypointRepolessBaselineExcludesGlobalGitConfig pins the
// entrypoint-side fix directly: the repo-less outer baseline's
// .git/info/exclude must carry the global git config's directory pattern, so
// `git add -A` never stages it and `git clean -fd` (no -x) never removes it.
func TestEntrypointRepolessBaselineExcludesGlobalGitConfig(t *testing.T) {
	h := newEntrypointHarness(t)

	if err, _, stderr := h.run(); err != nil {
		t.Fatalf("entrypoint run = %v, want nil\nstderr: %s", err, stderr)
	}

	// The protected artifact the finding names must exist (the entrypoint
	// writes it unconditionally via pacwai_write_git_config).
	cfgPath := filepath.Join(h.workspace, globalGitConfigRel)
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("global git config %q missing after the entrypoint run: %v", cfgPath, err)
	}

	excludePath := filepath.Join(h.workspace, ".git", "info", "exclude")
	raw, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", excludePath, err)
	}
	// The entrypoint appends one pattern per line and guards each with
	// `grep -qxF`, so the contract is an exact line, not a substring.
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == globalGitConfigExcludePattern {
			return
		}
	}
	t.Errorf("outer baseline exclude %q does not protect the global git config %q:\n%s\nwant an exact %q line (the directory pattern the baseline's exclude loop appends)",
		excludePath, globalGitConfigRel, raw, globalGitConfigExcludePattern)
}

// TestEntrypointRepolessBaselineKeepsGlobalGitConfigOutOfCommitAndClean pins
// both clauses of the finding against real Git objects:
//
//  1. "not committed as baseline noise" — the baseline commit (HEAD) must not
//     track .config/git/config;
//  2. "not removed by git clean/discard" — with the repository's ignore rule
//     in place, the runner's discard step `git clean -fd` (no -x) must leave
//     the file alone when it sits in the worktree untracked. This is the
//     discard shape to pin independently of how the index reached that state.
func TestEntrypointRepolessBaselineKeepsGlobalGitConfigOutOfCommitAndClean(t *testing.T) {
	h := newRealGitEntrypoint(t)

	h.run() // t.Fatal on failure: the real entrypoint against real git

	cfgPath := filepath.Join(h.workspace, globalGitConfigRel)
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("global git config %q missing after the entrypoint run: %v", cfgPath, err)
	}

	// Clause 1: the baseline commit must not carry the config. A Git failure
	// (for example, an unborn HEAD) is a test failure, not an empty tree that
	// would make this assertion pass vacuously.
	tree, treeStderr, treeErr := h.git("ls-tree", "-r", "--name-only", "HEAD")
	if treeErr != nil {
		t.Fatalf("git ls-tree HEAD failed: %v\n%s", treeErr, treeStderr)
	}
	for _, line := range strings.Split(strings.TrimSpace(tree), "\n") {
		if line != "" && line == globalGitConfigRel {
			t.Errorf("baseline commit tracks the protected global git config %q as baseline noise: %q", globalGitConfigRel, tree)
		}
	}

	// The ignore rule is the property that keeps `git clean -fd` (no -x) from
	// reaching the file; check it directly before the behavioral clean below.
	if out, errOut, err := h.git("check-ignore", "-v", "--", globalGitConfigRel); err != nil {
		t.Errorf("global git config %q is not ignored by the workspace repository: %s%s", globalGitConfigRel, out, errOut)
	}

	// Clause 2: reproduce the discard hazard with the protected file present
	// in the worktree but untracked in the index. Untrack it if the broken
	// baseline tracked it, then run the runner's step-3 command form:
	// `git clean -fd` — no -x, scoped to the whole workspace root (the
	// strongest form). A pre-existing tracked legacy file is deliberately not
	// rewritten here: the entrypoint must not rewrite a user's Git history or
	// stage unrelated changes during container startup.
	if _, _, err := h.git("ls-files", "--error-unmatch", "--", globalGitConfigRel); err == nil {
		if _, _, err := h.git("rm", "--cached", "-q", "--", globalGitConfigRel); err != nil {
			t.Fatalf("could not untrack %q to stage the discard shape: %v", globalGitConfigRel, err)
		}
	}
	cleanOut, cleanErrOut, err := h.git("clean", "-fd")
	if err != nil {
		t.Fatalf("git clean -fd failed: %s%s", cleanOut, cleanErrOut)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("git clean -fd removed the protected global git config (the discard hazard the finding names): %v\n git clean output: %s", err, cleanOut)
	}
	if string(after) != string(before) {
		t.Errorf("git clean -fd altered the protected global git config:\n got %q\nwant %q", after, before)
	}
}

// realGitEntrypoint runs the real entrypoint script (minus the final exec of
// the IDE binary) against a temp workspace with the REAL git binary — no
// stub — so the baseline commit and `git clean -fd` below are real Git
// objects. Hermetic like the stub harness: the developer shell's PACWAI_* and
// GIT_CONFIG_* environment is stripped, and the verification git calls point
// system/global config at a path that does not exist, so no machine gitconfig
// can contribute an excludesFile that would mask the entrypoint's own ignore
// rules.
type realGitEntrypoint struct {
	t                *testing.T
	workspace        string
	scriptDir        string
	missingGitConfig string
}

func newRealGitEntrypoint(t *testing.T) *realGitEntrypoint {
	t.Helper()
	dir := t.TempDir()
	h := &realGitEntrypoint{
		t:                t,
		workspace:        filepath.Join(dir, "workspace"),
		scriptDir:        filepath.Join(dir, "scripts"),
		missingGitConfig: filepath.Join(dir, "missing-gitconfig"),
	}
	if err := os.MkdirAll(h.workspace, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", h.workspace, err)
	}
	if err := os.MkdirAll(h.scriptDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", h.scriptDir, err)
	}
	return h
}

// run executes the transformed entrypoint (the only transformation being the
// /workspace → temp-workspace rewrite) with the system PATH — no stub git —
// and fails the test if the real entrypoint fails.
func (h *realGitEntrypoint) run() {
	h.t.Helper()

	raw, err := os.ReadFile(entrypointPath)
	if err != nil {
		h.t.Fatalf("ReadFile(%q): %v", entrypointPath, err)
	}
	script := string(raw)
	// Cut the final exec of the IDE server, exactly as the stub harness does:
	// everything before it is the container's real initialization work.
	idx := strings.Index(script, "\nexec /home/.openvscode-server")
	if idx < 0 {
		h.t.Fatalf("entrypoint.sh no longer ends with the openvscode-server exec line")
	}
	script = script[:idx] + "\n"
	script = strings.ReplaceAll(script, "/workspace", h.workspace)

	scriptPath := filepath.Join(h.scriptDir, "entrypoint-run.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		h.t.Fatalf("WriteFile(%q): %v", scriptPath, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "sh", scriptPath)
	cmd.Dir = h.workspace
	cmd.Env = h.childEnvironment()
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		h.t.Fatalf("entrypoint run = %v, want nil\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
}

// childEnvironment is hermetic like the stub harness: drop anything the
// developer shell may carry (PACWAI_*, GIT_CONFIG_*, GIT_ASKPASS), keep the
// system PATH so the REAL git binary is found, and set the one env the
// entrypoint requires.
func (h *realGitEntrypoint) childEnvironment() []string {
	h.t.Helper()
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PACWAI_") || strings.HasPrefix(name, "GIT_CONFIG_") || name == "GIT_ASKPASS" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "PACWAI_SESSION_ID=ses_baseline_test")
	return env
}

// git runs a verification git command against the workspace with a hermetic
// configuration: system and global config point at a path that does not
// exist (git silently treats a missing config as empty), so no machine
// gitconfig can contribute an excludesFile or safe.directory that would mask
// or change the behavior under test. It returns stdout, stderr, and the
// process error so callers can distinguish an assertion (check-ignore exit
// 1) from a transport failure (exit 128).
func (h *realGitEntrypoint) git(args ...string) (stdout, stderr string, err error) {
	h.t.Helper()
	env := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "GIT_CONFIG_") || name == "GIT_ASKPASS" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_CONFIG_SYSTEM="+h.missingGitConfig,
		"GIT_CONFIG_GLOBAL="+h.missingGitConfig,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = h.workspace
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}
