package models

import (
	"time"
)

// M1 SDLC domain types.

const (
	ProjectVisibilityPrivate   = "private"
	ProjectVisibilityWorkspace = "workspace"

	ProjRoleMaintainer = "maintainer"
	ProjRoleDeveloper  = "developer"
	ProjRoleViewer     = "viewer"

	StageIdeate  = "ideate"
	StagePlan    = "plan"
	StageExecute = "execute"
	StageReview  = "review"
	StageMerge   = "merge"

	SeedStaged           = "staged"
	SeedQueued           = "queued"
	SeedRunning          = "running"
	SeedAwaitingApproval = "awaiting_approval"
	SeedBlocked          = "blocked"
	SeedFailed           = "failed"
	SeedStopped          = "stopped"
	SeedMerged           = "merged"
	SeedClosed           = "closed"

	TaskTodo  = "todo"
	TaskDoing = "doing"
	TaskDone  = "done"

	RoutineStatusPending   = "pending"
	RoutineStatusRunning   = "running"
	RoutineStatusSucceeded = "succeeded"
	RoutineStatusFailed    = "failed"
	RoutineStatusCancelled = "cancelled"
	RoutineStatusTimeout   = "timeout"

	OverlapSkip           = "skip"
	OverlapQueueOne       = "queue_one"
	OverlapCancelPrevious = "cancel_previous"
)

// Stages is the ordered SDLC stage list.
var Stages = []string{StageIdeate, StagePlan, StageExecute, StageReview, StageMerge}

func newDomainID(prefix string) string { return newID(prefix) }

// NewProjectID / NewAgentID / ... generate prefixed IDs.
func NewProjectID() string    { return newDomainID("prj") }
func NewAgentID() string      { return newDomainID("agt") }
func NewSkillID() string      { return newDomainID("skl") }
func NewPolicyDefID() string  { return newDomainID("pld") }
func NewPolicyID() string     { return newDomainID("pol") }
func NewSeedID() string       { return newDomainID("sd") }
func NewSeedTaskID() string   { return newDomainID("st") }
func NewRoutineID() string    { return newDomainID("rut") }
func NewRoutineRunID() string { return newDomainID("rrun") }

// Project is an SDLC unit inside a workspace, owned by a team.
type Project struct {
	ID           string  `json:"id"`
	WorkspaceID  string  `json:"workspace_id"`
	TeamID       string  `json:"team_id"`
	Name         string  `json:"name"`
	Slug         string  `json:"slug"`
	RepoURL      *string `json:"repo_url,omitempty"`
	RepoProvider *string `json:"repo_provider,omitempty"`
	Visibility   string  `json:"visibility"`
	CreatedBy    *string `json:"created_by"`
	CreatedAt    any     `json:"created_at"`
}

// Agent is an AI agent definition: workspace-level or personal (owner).
// Exactly one of WorkspaceID / OwnerUserID is set.
type Agent struct {
	ID           string  `json:"id"`
	WorkspaceID  *string `json:"workspace_id"`
	Name         string  `json:"name"`
	Description  string  `json:"description"`
	Model        string  `json:"model"`
	SystemPrompt string  `json:"system_prompt"`
	ToolConfig   any     `json:"tool_config"`
	OwnerUserID  *string `json:"owner_user_id"`
	CreatedBy    *string `json:"created_by"`
	CreatedAt    any     `json:"created_at"`
}

// Skill is a SKILL.md-style capability: workspace-level or personal.
type Skill struct {
	ID          string     `json:"id"`
	WorkspaceID *string    `json:"workspace_id"`
	Slug        string     `json:"slug"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	BodyMD      string     `json:"body_md"`
	OwnerUserID *string    `json:"owner_user_id"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
	CreatedBy   *string    `json:"created_by"`
	CreatedAt   any        `json:"created_at"`
}

// PolicyDefinition is a named bundle of per-stage rules.
// WorkspaceID nil = instance-level definition.
type PolicyDefinition struct {
	ID          string  `json:"id"`
	WorkspaceID *string `json:"workspace_id"`
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	IsDefault   bool    `json:"is_default"`
	CreatedBy   *string `json:"created_by"`
	CreatedAt   any     `json:"created_at"`
}

// NewModelProviderID / NewRepoID / ... generate prefixed IDs.
func NewModelProviderID() string { return newDomainID("mp") }

// ModelProvider is an AI gateway endpoint configuration (M2 S1).
// WorkspaceID nil = instance-level. APIKeyEncrypted holds the AES-256-GCM
// blob; the plaintext key is returned once at creation/rotation and never
// in list/get responses (json:"-" keeps it out of every serialization).
type ModelProvider struct {
	ID              string  `json:"id"`
	WorkspaceID     *string `json:"workspace_id"`
	Name            string  `json:"name"`
	Slug            string  `json:"slug"`
	IsDefault       bool    `json:"is_default"`
	BaseURL         string  `json:"base_url"`
	APIKeyEncrypted []byte  `json:"-"`
	CreatedBy       *string `json:"created_by"`
	CreatedAt       any     `json:"created_at"`
}

// Policy is one stage rule of a definition (bundle level, project_id nil)
// or a project override (project_id set). NULL rule fields inherit.
type Policy struct {
	ID                 string  `json:"id"`
	PolicyDefinitionID string  `json:"policy_definition_id"`
	ProjectID          *string `json:"project_id"`
	Stage              string  `json:"stage"`
	AgentID            *string `json:"agent_id,omitempty"`
	Enabled            *bool   `json:"enabled,omitempty"`
	RequiresApproval   *bool   `json:"requires_approval,omitempty"`
	MinApprovers       *int    `json:"min_approvers,omitempty"`
	MinApproverRole    *string `json:"min_approver_role,omitempty"`
	AllowAutoApprove   *bool   `json:"allow_auto_approve,omitempty"`
	AllowSelfApproval  *bool   `json:"allow_self_approval,omitempty"`
	MaxAttempts        *int    `json:"max_attempts,omitempty"`
	TimeoutMinutes     *int    `json:"timeout_minutes,omitempty"`
}

// Seed is an SDLC work item flowing through the five stages.
type Seed struct {
	ID                 string  `json:"id"`
	ProjectID          string  `json:"project_id"`
	Title              string  `json:"title"`
	BodyMD             string  `json:"body_md"`
	Specification      *string `json:"specification,omitempty"`
	CurrentStage       *string `json:"current_stage,omitempty"`
	Status             string  `json:"status"`
	BlockedReason      *string `json:"blocked_reason,omitempty"`
	PolicyDefinitionID *string `json:"policy_definition_id,omitempty"`
	StartedBy          *string `json:"started_by,omitempty"`
	CreatedBy          *string `json:"created_by"`
	CreatedAt          any     `json:"created_at"`
	UpdatedAt          any     `json:"updated_at"`
}

// SeedTask is a checklist/execution task attached to a seed.
type SeedTask struct {
	ID          string  `json:"id"`
	SeedID      string  `json:"seed_id"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Status      string  `json:"status"`
	AgentID     *string `json:"agent_id,omitempty"`
	Position    int     `json:"position"`
	CreatedBy   *string `json:"created_by"`
	CreatedAt   any     `json:"created_at"`
	UpdatedAt   any     `json:"updated_at"`
}

// Routine is a scheduled (or on-demand) agent run on a workspace/project.
type Routine struct {
	ID                  string     `json:"id"`
	WorkspaceID         string     `json:"workspace_id"`
	ProjectID           *string    `json:"project_id,omitempty"`
	Name                string     `json:"name"`
	Slug                string     `json:"slug"`
	Cron                string     `json:"cron"`
	PromptMD            string     `json:"prompt_md"`
	AgentID             string     `json:"agent_id"`
	MaxCostPerRun       *float64   `json:"max_cost_per_run,omitempty"`
	OverlapPolicy       string     `json:"overlap_policy"`
	MaxAttempts         int        `json:"max_attempts"`
	TimeoutMinutes      int        `json:"timeout_minutes"`
	Enabled             bool       `json:"enabled"`
	NextRunAt           *time.Time `json:"next_run_at,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	CreatedBy           *string    `json:"created_by"`
	CreatedAt           any        `json:"created_at"`
}

// RoutineRun is one execution of a routine (created by the scheduler, M2).
type RoutineRun struct {
	ID         string     `json:"id"`
	RoutineID  string     `json:"routine_id"`
	Status     string     `json:"status"`
	SeedID     *string    `json:"seed_id,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      *string    `json:"error,omitempty"`
}
