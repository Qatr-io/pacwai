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

const (
	ProviderTypeAnthropic        = "anthropic"
	ProviderTypeOpenAI           = "openai"
	ProviderTypeOpenAICompatible = "openai_compatible"
	ProviderTypeOther            = "other"

	ProviderScopeInstance  = "instance"
	ProviderScopeWorkspace = "workspace"
	ProviderScopeProject   = "project"
	ProviderScopeUser      = "user"
)

// ProviderScope identifies exactly one local configuration scope. All nil
// fields mean instance; otherwise exactly one field must be set.
type ProviderScope struct {
	WorkspaceID *string `json:"workspace_id,omitempty"`
	ProjectID   *string `json:"project_id,omitempty"`
	OwnerUserID *string `json:"owner_user_id,omitempty"`
}

// Rank orders inheritance from the least specific (instance) to the most
// specific (user) scope.
func (s ProviderScope) Rank() int {
	switch {
	case s.OwnerUserID != nil:
		return 3
	case s.ProjectID != nil:
		return 2
	case s.WorkspaceID != nil:
		return 1
	default:
		return 0
	}
}

// Name returns the stable API name of the scope.
func (s ProviderScope) Name() string {
	switch s.Rank() {
	case 3:
		return ProviderScopeUser
	case 2:
		return ProviderScopeProject
	case 1:
		return ProviderScopeWorkspace
	default:
		return ProviderScopeInstance
	}
}

// Valid reports whether at most one scope column is populated.
func (s ProviderScope) Valid() bool {
	n := 0
	for _, v := range []*string{s.WorkspaceID, s.ProjectID, s.OwnerUserID} {
		if v != nil {
			n++
		}
	}
	return n <= 1
}

// ProviderModel is one manually administered model offered by a provider.
// IsDefault identifies the explicitly selected enabled model; normalize and
// persistence keep this flag consistent with Enabled.
type ProviderModel struct {
	ID        string `json:"id"`
	Enabled   bool   `json:"enabled"`
	IsDefault bool   `json:"is_default"`
}

// ModelProvider is a local AI gateway endpoint configuration (M2 S1 + 0013).
// APIKeyEncrypted holds the optional AES-256-GCM blob. Plaintext keys are
// accepted only in write requests and are never serialized in responses.
type ModelProvider struct {
	ID              string          `json:"id"`
	WorkspaceID     *string         `json:"workspace_id"`
	ProjectID       *string         `json:"project_id"`
	OwnerUserID     *string         `json:"owner_user_id"`
	Name            string          `json:"name"`
	Slug            string          `json:"slug"`
	ProviderType    string          `json:"provider_type"`
	IsDefault       bool            `json:"is_default"`
	BaseURL         string          `json:"base_url"`
	Models          []ProviderModel `json:"models"`
	APIKeyEncrypted []byte          `json:"-"`
	CreatedBy       *string         `json:"created_by"`
	CreatedAt       any             `json:"created_at"`
}

// Scope returns the provider's local scope.
func (p ModelProvider) Scope() ProviderScope {
	return ProviderScope{WorkspaceID: p.WorkspaceID, ProjectID: p.ProjectID, OwnerUserID: p.OwnerUserID}
}

// DefaultModel returns the enabled explicit default, falling back to the first
// enabled model when no explicit default is present.
func (p ModelProvider) DefaultModel() string {
	firstEnabled := ""
	haveFirstEnabled := false
	for _, model := range p.Models {
		if !model.Enabled {
			continue
		}
		if model.IsDefault {
			return model.ID
		}
		if !haveFirstEnabled {
			firstEnabled = model.ID
			haveFirstEnabled = true
		}
	}
	return firstEnabled
}

// ModelProviderPreset is a public, keyless starting configuration. Presets are
// copied into a local model_provider row when the user creates one.
type ModelProviderPreset struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	ProviderType string `json:"provider_type"`
	BaseURL      string `json:"base_url"`
}

// ModelProviderKeyOverride replaces or explicitly clears the key for one
// provider definition at one scope. It deliberately has no endpoint fields.
type ModelProviderKeyOverride struct {
	ProviderID      string  `json:"provider_id"`
	WorkspaceID     *string `json:"workspace_id,omitempty"`
	ProjectID       *string `json:"project_id,omitempty"`
	OwnerUserID     *string `json:"owner_user_id,omitempty"`
	APIKeyEncrypted []byte  `json:"-"`
	Cleared         bool    `json:"cleared"`
	CreatedAt       any     `json:"created_at"`
	UpdatedAt       any     `json:"updated_at"`
}

// EffectiveModelProvider is a sanitized definition visible in a context. The
// encrypted key never appears; APIKeySet describes the winning key override or
// the definition's own key, and KeySource explains where that key came from.
type EffectiveModelProvider struct {
	ModelProvider
	OriginScope        string `json:"origin_scope"`
	Inherited          bool   `json:"inherited"`
	IsEffectiveDefault bool   `json:"is_effective_default"`
	APIKeySet          bool   `json:"api_key_set"`
	KeySource          string `json:"key_source"`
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
