package models

// M3 Git-credentials types (plan «Gestion + résolution», migration 0016):
// the credential-access vocabulary shared by the workspace repo registry
// (repo.token_access / repo.stage_permissions), the project↔repo links
// (project_repo) and the resolver result.

const (
	// TokenAccessRead / TokenAccessReadWrite declare the capability of a
	// stored git credential (repo.token_access for the inherited workspace
	// credential, project_repo.token_access for a project override). The
	// declaration constrains what pacwai may do with the credential; it is
	// NOT a proof of the PAT's real scope on the host — write stages still
	// require a read/write PAT on the server side.
	TokenAccessRead      = "read"
	TokenAccessReadWrite = "read_write"
)

const (
	// RepoOperationRead / RepoOperationReadWrite are the explicit git
	// operations ResolveRepoAccess accepts. There is no implicit operation:
	// callers always name exactly one repo and one operation.
	RepoOperationRead      = "read"
	RepoOperationReadWrite = "read_write"
)

const (
	// RepoAccessSourceWorkspace / RepoAccessSourceProject identify which
	// credential tier a resolved RepoAccess came from: the workspace
	// credential (link inheritance) or the project's encrypted override.
	RepoAccessSourceWorkspace = "workspace"
	RepoAccessSourceProject   = "project"
)

// ProjectRepoLink is one project↔workspace-repo link (project_repo) with
// the repository and credential METADATA the project views need. It
// deliberately carries no token and no encrypted blob: listings and mutation
// responses expose token_access / override_token_set metadata only. The
// override token is write-only and is never returned. OverrideTokenAccess nil
// = the link inherits the workspace credential.
//
// ID is the public repo identifier. RepoID is retained as an internal alias
// for existing domain callers, but is never serialized as a second, divergent
// API field. TokenSet describes the workspace credential; Source and the
// override fields describe only this project link.
type ProjectRepoLink struct {
	ID                  string            `json:"id"`
	RepoID              string            `json:"-"`
	WorkspaceID         string            `json:"workspace_id"`
	ProjectID           string            `json:"project_id"`
	Provider            string            `json:"provider"`
	BaseURL             string            `json:"base_url"`
	Owner               string            `json:"owner"`
	Name                string            `json:"name"`
	TokenAccess         string            `json:"token_access"`
	StagePermissions    map[string]string `json:"stage_permissions"`
	TokenSet            bool              `json:"token_set"`
	Source              string            `json:"source"`
	OverrideTokenSet    bool              `json:"override_token_set"`
	OverrideTokenAccess *string           `json:"override_token_access,omitempty"`
	CreatedBy           *string           `json:"created_by"`
	CreatedAt           any               `json:"created_at"`
	LinkedAt            any               `json:"-"`
}

// RepoAccess is the resolved git credential for one explicit
// (project, repo, stage, operation) request. Source names the winning
// credential tier, Permission is the effective access (the minimum of the
// workspace stage policy, the fixed stage cap and the SELECTED credential's
// declared token_access). Token holds the decrypted credential for the
// calling execution path only — json:"-" guarantees it can never serialize
// into a response; callers must not log it.
type RepoAccess struct {
	RepoID     string `json:"repo_id"`
	ProjectID  string `json:"project_id"`
	Stage      string `json:"stage"`
	Source     string `json:"source"`
	Permission string `json:"permission"`
	Provider   string `json:"provider"`
	BaseURL    string `json:"base_url"`
	Owner      string `json:"owner"`
	Name       string `json:"name"`
	Token      string `json:"-"`
}
