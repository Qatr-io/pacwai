// Package provider abstracts the external git hosting API used by the M2
// finalize phase (push branch, open PR, set status, comment) and by repo
// provisioning. Two implementations ship: gitea (REST API v1) and mock
// (in-memory, for CI/dev/local — PACWAI_GIT_PROVIDER=mock).
//
// Tokens are passed per call and never stored here: the control plane
// decrypts the repo token (AES-256-GCM) at call time and hands it over.
package provider

import (
	"context"
	"fmt"
)

// RepoRef identifies a repository on the provider.
type RepoRef struct {
	BaseURL string // provider instance, e.g. https://gitea.example.com
	Owner   string // user or org owning the repository
	Name    string
}

// CreateRepoIn creates a new empty repository.
type CreateRepoIn struct {
	Ref      RepoRef
	Token    string
	AutoInit bool // create an initial README so the repo is cloneable
}

// BranchIn creates a branch from an existing ref (branch/tag/sha).
type BranchIn struct {
	Ref     RepoRef
	Token   string
	Branch  string
	FromRef string
}

// PushIn pushes the local working tree's branch to the remote.
// LocalDir is the repository checkout; the push runs over HTTPS with the
// token embedded in the remote URL for this call only.
type PushIn struct {
	Ref      RepoRef
	Token    string
	LocalDir string
	Branch   string
	Force    bool
}

// PREIn opens a pull request; CreatePR returns the PR HTML URL.
type PREIn struct {
	Ref   RepoRef
	Token string
	Head  string
	Base  string
	Title string
	Body  string
}

// PRInfo is one pull request as returned by ListPRs.
type PRInfo struct {
	Index   int    `json:"index"`
	Head    string `json:"head"`
	Base    string `json:"base"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	HTMLURL string `json:"html_url"`
}

// PRListIn lists pull requests; Head and State are optional filters.
type PRListIn struct {
	Ref   RepoRef
	Token string
	Head  string
	State string // open | closed | all (default open)
}

// StatusIn sets a commit status. State: success | failure | warning |
// error (provider vocabulary).
type StatusIn struct {
	Ref         RepoRef
	Token       string
	SHA         string
	State       string
	Context     string
	Description string
}

// CommentIn comments on a pull request (issue-indexed on Gitea).
type CommentIn struct {
	Ref        RepoRef
	Token      string
	IssueIndex int
	Body       string
}

// Provider is the delivery API the finalize phase needs.
type Provider interface {
	// CreateRepo creates the repository and returns the ref actually
	// created (the org fallback may move it under the token's user).
	CreateRepo(ctx context.Context, in CreateRepoIn) (RepoRef, error)
	CreateBranch(ctx context.Context, in BranchIn) error
	Push(ctx context.Context, in PushIn) error
	CreatePR(ctx context.Context, in PREIn) (string, error)
	ListPRs(ctx context.Context, in PRListIn) ([]PRInfo, error)
	SetStatus(ctx context.Context, in StatusIn) error
	Comment(ctx context.Context, in CommentIn) error
}

// New builds a provider by kind. The kind must be explicit ("gitea" or
// "mock"): an empty default would silently ship in-memory delivery to
// production when PACWAI_GIT_PROVIDER is forgotten (S7 wiring reads the
// config and passes it here).
func New(kind string) (Provider, error) {
	switch kind {
	case "gitea":
		return &Gitea{}, nil
	case "mock":
		return NewMock(), nil
	default:
		return nil, fmt.Errorf("git provider must be set explicitly: %q (gitea|mock)", kind)
	}
}
