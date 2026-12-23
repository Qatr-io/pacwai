// Package models holds the shared domain types and ID generation.
package models

import (
	"crypto/rand"
	"fmt"
)

// Roles.
const (
	OrgRoleAdmin  = "admin"
	OrgRoleMember = "member"

	WSRoleAdmin  = "admin"
	WSRoleMember = "member"

	SourceManual = "manual"
	SourceSSO    = "sso"

	UserStatusActive    = "active"
	UserStatusSuspended = "suspended"

	PreferredAgentOpenCode = "opencode"

	WSStatusActive    = "active"
	WSStatusSuspended = "suspended"
	WSStatusArchived  = "archived"
)

func newID(prefix string) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err) // rand.Read cannot fail on supported platforms
	}
	return fmt.Sprintf("%s_%x", prefix, b)
}

// NewUserID generates a user ID.
func NewUserID() string { return newID("usr") }

// NewWorkspaceID generates a workspace ID.
func NewWorkspaceID() string { return newID("wsp") }

// NewTeamID generates a team ID.
func NewTeamID() string { return newID("team") }

// NewSsoBindingID generates an SSO binding ID.
func NewSsoBindingID() string { return newID("sgb") }

// User is an instance-level account. The personal domain (PATs, personal
// keys/agents/skills) lives on the user, not on any workspace.
type User struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	DisplayName    string `json:"display_name"`
	OrgRole        string `json:"org_role"`
	Status         string `json:"status"`
	PreferredAgent string `json:"preferred_agent"`
	CreatedAt      any    `json:"created_at"`

	// PasswordHash is never serialized; it is only carried by queries that
	// need to verify credentials (login).
	PasswordHash string `json:"-"`
}

// PAT is a personal access token metadata row. Write-only: the plaintext
// exists only at out-of-band provisioning time and is never stored or
// serialized here — only its sha256 hash lives in pat.token_hash.
type PAT struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Name      string `json:"name"`
	ExpiresAt any    `json:"expires_at"`
	CreatedAt any    `json:"created_at"`
}

// Workspace is a tenant: a set of teams, projects, shared agents and settings.
type Workspace struct {
	ID        string            `json:"id"`
	Slug      string            `json:"slug"`
	Name      string            `json:"name"`
	Status    string            `json:"status"`
	Settings  WorkspaceSettings `json:"settings"`
	CreatedBy *string           `json:"created_by"`
	CreatedAt any               `json:"created_at"`
}

// WorkspaceSettings is the workspace configuration. M1: default policy
// definition for new seeds; M2/M3 extend it.
type WorkspaceSettings struct {
	DefaultPolicyDefinitionID *string `json:"default_policy_definition_id"`
}

// Team is a human grouping inside a workspace.
type Team struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	CreatedBy   *string `json:"created_by"`
	CreatedAt   any     `json:"created_at"`
	MemberCount *int    `json:"member_count,omitempty"`
}

// SsoGroupBinding maps an OIDC group claim to a membership (M3 activates it).
type SsoGroupBinding struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	GroupClaim  string  `json:"group_claim"`
	TeamID      *string `json:"team_id"`
	Role        string  `json:"role"`
	CreatedAt   any     `json:"created_at"`
}
