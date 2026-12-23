package models

// M2 execution types (design §3 M2, plan m2-plan S2).

const (
	RunPending          = "pending"
	RunPreparing        = "preparing"
	RunRunning          = "running"
	RunAwaitingApproval = "awaiting_approval"
	RunSucceeded        = "succeeded"
	RunFailed           = "failed"
	RunStopped          = "stopped"
	RunTimeout          = "timeout"

	RunEventLog              = "log"
	RunEventArtifact         = "artifact"
	RunEventApprovalRequest  = "approval_request"
	RunEventApprovalDecision = "approval_decision"
	RunEventError            = "error"
	RunEventStageOutput      = "stage_output"

	ApprovalPending          = "pending"
	ApprovalApproved         = "approved"
	ApprovalDeclined         = "declined"
	ApprovalChangesRequested = "changes_requested"
	ApprovalTimeout          = "timeout"

	RepoProviderGitea  = "gitea"
	RepoProviderGitHub = "github"
	// RepoProviderGitLab joins the vocabulary in the persistent-storage
	// slice (plan §3, migration 0017). GitLab subgroup owners
	// (owner="group/subgroup") are first-class: the owner path stays one
	// normalized segment string downstream.
	RepoProviderGitLab = "gitlab"
)

func NewRunID() string      { return newDomainID("run") }
func NewApprovalID() string { return newDomainID("appr") }
func NewRepoID() string     { return newDomainID("rpo") }

// Run is one execution of one stage of one seed.
type Run struct {
	ID           string  `json:"id"`
	SeedID       string  `json:"seed_id"`
	Stage        string  `json:"stage"`
	Attempt      int     `json:"attempt"`
	Status       string  `json:"status"`
	K8sNamespace *string `json:"k8s_namespace"`
	K8sPod       *string `json:"k8s_pod"`
	Model        *string `json:"model"`
	AgentID      *string `json:"agent_id"`
	StartedAt    any     `json:"started_at"`
	FinishedAt   any     `json:"finished_at"`
	Output       any     `json:"output"`
	CreatedAt    any     `json:"created_at"`
}

// RunEvent is one append-only timeline entry of a run.
type RunEvent struct {
	ID        int64  `json:"id"`
	RunID     string `json:"run_id"`
	Kind      string `json:"kind"`
	Payload   any    `json:"payload"`
	CreatedAt any    `json:"created_at"`
}

// Approval is a human decision request on a run's stage gate.
type Approval struct {
	ID            string  `json:"id"`
	RunID         string  `json:"run_id"`
	Stage         string  `json:"stage"`
	Status        string  `json:"status"`
	RequestedBy   *string `json:"requested_by"`
	DecidedBy     *string `json:"decided_by"`
	Justification *string `json:"justification"`
	DecisionNote  *string `json:"decision_note"`
	DecidedAt     any     `json:"decided_at"`
	TimeoutAt     any     `json:"timeout_at"`
}

// ApprovalDecision is one user's decision on an approval request (S4).
// The approval reaches its terminal state when the quorum (min_approvers
// distinct approvals) is met; declines and changes_requested resolve it
// immediately. approval.decided_by records the deciding user.
type ApprovalDecision struct {
	ID         int64   `json:"id"`
	ApprovalID string  `json:"approval_id"`
	UserID     string  `json:"user_id"`
	Decision   string  `json:"decision"`
	Note       *string `json:"note,omitempty"`
	CreatedAt  any     `json:"created_at"`
}

// Repo is a workspace-scoped external repository reference. The token is
// stored AES-256-GCM encrypted (SecretsEncrypted json:"-") and is write-only:
// API responses never return it; credential presence is exposed as metadata.
// Uniqueness is case-insensitive on (workspace, provider, owner, name) — Gitea
// and GitHub treat repository names case-insensitively. TokenAccess declares
// the capability of the stored credential and StagePermissions the
// workspace stage policy ({stage: "read"|"read_write"}; an absent stage
// denies) — see migration 0016.
type Repo struct {
	ID               string            `json:"id"`
	WorkspaceID      string            `json:"workspace_id"`
	Provider         string            `json:"provider"`
	BaseURL          string            `json:"base_url"`
	Owner            string            `json:"owner"`
	Name             string            `json:"name"`
	TokenAccess      string            `json:"token_access"`
	StagePermissions map[string]string `json:"stage_permissions"`
	SecretsEncrypted []byte            `json:"-"`
	CreatedBy        *string           `json:"created_by"`
	CreatedAt        any               `json:"created_at"`
}
