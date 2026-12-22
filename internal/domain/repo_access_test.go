// Input-validation tests for the Git-credentials domain slice (workspace
// repo registry with token_access + stage_permissions, project links and
// ResolveRepoAccess — see plan «Gestion + résolution»).
//
// These tests run WITHOUT a database: CreateRepoWithAccess must reject
// invalid input before touching the pool — the house pattern established by
// CreateRepo (validateRepoInput first, then encrypt, then INSERT). The
// Service is built with a nil pool so any query attempt would panic loudly
// instead of silently passing.
package domain

import (
	"context"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// raNoDBService builds a Service whose pool is nil: every asserted call must
// fail input validation before any database access.
func raNoDBService(t *testing.T) *Service {
	t.Helper()
	svc, err := New(nil, providerPGTestSecret)
	if err != nil {
		t.Fatalf("New(nil pool): %v", err)
	}
	return svc
}

// TestRepoAccessCreateInputValidation pins the write-time contract of
// CreateRepoWithAccess: provider/base_url/owner/name/token/token_access are
// validated before anything is stored. token_access must be exactly
// "read" or "read_write" — no defaults, no case folding.
func TestRepoAccessCreateInputValidation(t *testing.T) {
	svc := raNoDBService(t)
	ctx := context.Background()

	const (
		okProvider = models.RepoProviderGitea
		okBaseURL  = "https://git.example.com"
		okOwner    = "acme"
		okName     = "api"
		okToken    = "tok"
	)

	cases := []struct {
		name        string
		provider    string
		baseURL     string
		owner       string
		name_       string
		token       string
		tokenAccess string
	}{
		// "bitbucket" is a genuinely unknown provider. NOTE: "gitlab" is NO
		// LONGER unknown — migration 0017 added it to the vocabulary in
		// lockstep with the domain (models.RepoProviderGitLab); its
		// acceptance is pinned by TestGitLabRepoProviderAcceptedByDomain and
		// must never be re-invalidated here.
		{"unknown provider (bitbucket)", "bitbucket", okBaseURL, okOwner, okName, okToken, "read"},
		{"base url without scheme", okProvider, "git.example.com", okOwner, okName, okToken, "read"},
		{"base url with embedded credentials", okProvider, "https://u:p@git.example.com", okOwner, okName, okToken, "read"},
		{"empty owner", okProvider, okBaseURL, "", okName, okToken, "read"},
		{"empty name", okProvider, okBaseURL, okOwner, "", okToken, "read"},
		{"empty token", okProvider, okBaseURL, okOwner, okName, "", "read"},
		{"empty tokenAccess", okProvider, okBaseURL, okOwner, okName, okToken, ""},
		{"unknown tokenAccess", okProvider, okBaseURL, okOwner, okName, okToken, "write"},
		{"tokenAccess is case-sensitive", okProvider, okBaseURL, okOwner, okName, okToken, "Read"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.CreateRepoWithAccess(ctx, "ws-any", tt.provider, tt.baseURL, tt.owner, tt.name_, tt.token, tt.tokenAccess, "usr-any")
			pgRequireErrKind(t, err, org.ErrInvalid, "CreateRepoWithAccess("+tt.name+")")
		})
	}
}
