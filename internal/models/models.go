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

	UserStatusActive     = "active"
	UserStatusSuspended  = "suspended"
	WSStatusActive       = "active"
	WSStatusSuspended    = "suspended"
	WSStatusArchived     = "archived"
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

// NewPATID generates a PAT ID.
func NewPATID() string { return newID("pat") }

// NewWorkspaceID generates a workspace ID.
func NewWorkspaceID() string { return newID("wsp") }

// NewTeamID generates a team ID.
func NewTeamID() string { return newID("team") }

// NewSsoBindingID generates an SSO binding ID.
func NewSsoBindingID() string { return newID("sgb") }

// User is an instance-level account. The personal domain (PATs, personal
// keys/agents/skills) lives on the user, not on any workspace.
type User struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	OrgRole     string `json:"org_role"`
	Status      string `json:"status"`
	CreatedAt   any    `json:"created_at"`

	// PasswordHash is never serialized; it is only carried by queries that
	// need to verify credentials (login).
	PasswordHash string `json:"-"`
}

// PAT is a personal access token (plaintext returned once at creation).
type PAT struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Name      string `json:"name"`
	Token     string `json:"token,omitempty"`
	ExpiresAt any    `json:"expires_at"`
	CreatedAt any    `json:"created_at"`
}

// Workspace is a tenant: a set of teams, projects, shared agents and settings.
type Workspace struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedBy *string `json:"created_by"`
	CreatedAt any    `json:"created_at"`
}

// WorkspaceMember binds a user to a workspace with a role.
type WorkspaceMember struct {
	WorkspaceID string `json:"workspace_id"`
	UserID      string `json:"user_id"`
	Role        string `json:"role"`
	Source      string `json:"source"`
}

// Team is a human grouping inside a workspace.
type Team struct {
	ID           string  `json:"id"`
	WorkspaceID  string  `json:"workspace_id"`
	Slug         string  `json:"slug"`
	Name         string  `json:"name"`
	CreatedBy    *string `json:"created_by"`
	CreatedAt    any     `json:"created_at"`
	MemberCount  *int    `json:"member_count,omitempty"`
}

// TeamMember binds a user to a team with a role.
type TeamMember struct {
	TeamID  string `json:"team_id"`
	UserID  string `json:"user_id"`
	Role    string `json:"role"`
	Source  string `json:"source"`
}

// SsoGroupBinding maps an OIDC group claim to a membership (M3 activates it).
type SsoGroupBinding struct {
	ID           string  `json:"id"`
	WorkspaceID  string  `json:"workspace_id"`
	GroupClaim   string  `json:"group_claim"`
	TeamID       *string `json:"team_id"`
	Role         string  `json:"role"`
	CreatedAt    any     `json:"created_at"`
}
