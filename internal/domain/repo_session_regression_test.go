// Regression coverage for the interaction between workspace repositories and
// interactive session credentials under the multi-repo clone contract
// (plan «Sessions VS Code — PVC persistant et clonage multi-dépôts», §3 and
// §5).
//
// A project repository link (including a project token override) changes what
// the session runner RECEIVES — the full sanitized repo manifest — but never
// the credential chosen for StartAgentSession:
//
//   - SessionRequest.Repos carries EVERY project link (no "first repo"), in
//     the stable provider/owner/name order of ListProjectRepoLinks, as
//     sanitized identity metadata: ID, Provider, BaseURL, Owner, Name and
//     the normalized workspace-relative Path the entrypoint revalidates
//     ("provider/owner/name" — the on-disk target /workspace/<path> is the
//     entrypoint's derivation, not the manifest value); never a token;
//   - SessionRequest.GitToken remains exclusively the owner's personal
//     user_secret.git token — the sole clone credential;
//   - workspace repo tokens and project token overrides never surface in
//     SessionRequest.GitToken or in any other field of the request, the repo
//     manifest included;
//   - with repo links and NO personal PAT, the start fails BEFORE the runner:
//     no StartSession call at all, and never a substitution from the
//     workspace/project credentials. The clone hosts are allowlisted here so
//     this failure is unambiguously the missing PAT — the empty-allowlist
//     fail-closed gate has its own dedicated coverage.
//
// The model-provider credential path is preserved: successful starts use a
// resolved default provider with an enabled catalog, keeping the provider and
// Git sentinels distinct.
package domain

import (
	"context"
	"reflect"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/runner"
)

func TestRepoSessionKeepsPersonalGitTokenWithProjectRepoOverride(t *testing.T) {
	svc, _ := newProviderPGService(t)
	rec := psxWireSessionRunner(t, svc)
	ctx := context.Background()

	const (
		personalGitToken = "repo-session-personal-git-sentinel"
		workspaceToken   = "repo-session-workspace-sentinel"
		overrideToken    = "repo-session-project-override-sentinel"
		providerToken    = "repo-session-provider-secret-sentinel"
		workspaceToken2  = "repo-session-workspace2-sentinel"
	)

	if _, err := svc.CreateUserSecret(ctx, pgTestUserAlice, models.SecretKindGit, personalGitToken); err != nil {
		t.Fatalf("CreateUserSecret(personal git): %v", err)
	}

	// Two links: the original override scenario (gitea, project token
	// override) plus an inherited link (github, no override), so the manifest
	// must carry EVERY link — not a "first repo" — with the identity metadata
	// and normalized path the entrypoint revalidates (plan §3).
	repo := raRepoWithPolicy(t, svc, pgTestWsAlpha, "session-owner", "session-regression", workspaceToken, "read_write",
		map[string]string{models.StageExecute: "read_write"})
	raLink(t, svc, pgTestPrjOne, repo.ID)
	raSetOverride(t, svc, pgTestPrjOne, repo.ID, overrideToken, "read_write")

	ghRepo, err := svc.CreateRepoWithAccess(ctx, pgTestWsAlpha, models.RepoProviderGitHub, "https://github.com",
		"acme", "web", workspaceToken2, models.TokenAccessRead, pgTestUserAlice)
	if err != nil {
		t.Fatalf("CreateRepoWithAccess(github acme/web): %v", err)
	}
	raLink(t, svc, pgTestPrjOne, ghRepo.ID)

	// The clone hosts are admin-authorized (the allowlist is fail-closed per
	// plan §3). Authorizing them here isolates the manifest + personal-
	// credential contract under test: a start that succeeds or fails below is
	// decided by the repo/PAT rules alone, never by the allowlist gate.
	if _, err := svc.PutInstanceGitCloneSettings(ctx, []string{"git.example.com", "github.com"}); err != nil {
		t.Fatalf("PutInstanceGitCloneSettings: %v", err)
	}

	// A resolved default provider with an enabled catalog is required for a
	// successful start. Its key remains distinct from the personal Git PAT.
	provider := pgCreateProvider(t, svc, pgTestUserAlice, models.ProviderScope{}, CreateModelProviderInput{
		Name: "Repo Session Default", Slug: "repo-session-default", BaseURL: "https://repo-session-default.example.com/v1",
		ProviderType: models.ProviderTypeOpenAICompatible, APIKey: providerToken, IsDefault: true,
	})
	psxSetCatalog(t, svc, provider.ID, "repo-session-default-model")

	// ---------- Phase 1: with the personal PAT, the manifest rides the request ----------

	req := psxStartOnce(t, svc, rec, pgTestUserAlice, pgTestPrjOne)

	if rec.startCount() != 1 {
		t.Errorf("session runner received %d StartSession calls, want exactly 1", rec.startCount())
	}
	// The personal PAT is the sole clone credential on the request — the
	// project override and both workspace tokens exist and must not be used.
	if req.GitToken != personalGitToken {
		t.Errorf("SessionRequest.GitToken = %q, want personal Git token %q", req.GitToken, personalGitToken)
	}
	if req.ProviderToken != providerToken {
		t.Errorf("SessionRequest.ProviderToken = %q, want the resolved default provider key %q", req.ProviderToken, providerToken)
	}

	// The full sanitized manifest: every link, in the stable provider/owner/
	// name order of ListProjectRepoLinks ("gitea" < "github"), carrying the
	// repo identity and the normalized workspace-relative path — and nothing
	// else.
	if len(req.Repos) != 2 {
		t.Errorf("SessionRequest.Repos has %d entries, want 2 (every project link, no 'first repo' selection): %+v",
			len(req.Repos), req.Repos)
	} else {
		want := []runner.SessionRepo{
			{ID: repo.ID, Provider: "gitea", BaseURL: raBaseURL, Owner: "session-owner", Name: "session-regression",
				Path: "gitea/session-owner/session-regression"},
			{ID: ghRepo.ID, Provider: "github", BaseURL: "https://github.com", Owner: "acme", Name: "web",
				Path: "github/acme/web"},
		}
		for i := range want {
			if req.Repos[i] != want[i] {
				t.Errorf("SessionRequest.Repos[%d] = %+v, want %+v", i, req.Repos[i], want[i])
			}
		}
	}

	// Workspace tokens and the project override never ride the request — in
	// any field, the repo manifest included. (Repo IDENTITY is required here,
	// so it is asserted above, not forbidden.)
	for _, forbidden := range []string{workspaceToken, workspaceToken2, overrideToken} {
		rsrAssertNoStringField(t, reflect.ValueOf(req), forbidden)
	}

	// ---------- Phase 2: links without a personal PAT fail before the runner ----------

	// The old contract allowed an empty GitToken here; the revised contract
	// inverts it: with links present, the personal PAT is mandatory and its
	// absence fails the start BEFORE any pod — no empty-token start, no
	// fallback to the workspace/project credentials.
	if err := svc.DeleteUserSecret(ctx, pgTestUserAlice, models.SecretKindGit); err != nil {
		t.Fatalf("DeleteUserSecret(personal git): %v", err)
	}
	before := rec.startCount()
	sess := psxCreateSession(t, svc, pgTestUserAlice, pgTestPrjOne)
	got, err := svc.StartAgentSession(ctx, pgTestUserAlice, pgTestPrjOne, sess.ID)
	if err == nil {
		t.Fatalf("StartAgentSession with repo links and no personal PAT succeeded (session %+v), want an explicit failure before the runner", got)
	}
	if got != nil {
		t.Errorf("StartAgentSession returned a session despite the error: %+v", got)
	}
	if n := rec.startCount(); n != before {
		t.Errorf("session runner received %d StartSession call(s) without a personal PAT (%d before the attempt), want no new call: the start must fail before the runner and never fall back to workspace/project credentials",
			n, before)
	}
}

// rsrAssertNoStringField walks every string value reachable from v —
// recursing through structs, slices, arrays and non-nil pointers — and fails
// when one equals a forbidden sentinel. The personal PAT is the ONLY clone
// credential, so workspace repo tokens and project token overrides must never
// ride along on the session request, in any field, the repo manifest included.
func rsrAssertNoStringField(t *testing.T, v reflect.Value, forbidden ...string) {
	t.Helper()
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			rsrAssertNoStringField(t, v.Field(i), forbidden...)
		}
	case reflect.String:
		for _, f := range forbidden {
			if v.String() == f {
				t.Errorf("SessionRequest carries forbidden repository credential value %q; the clone credential must remain the personal PAT only", f)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			rsrAssertNoStringField(t, v.Index(i), forbidden...)
		}
	}
}
