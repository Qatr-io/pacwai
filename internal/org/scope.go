package org

import (
	"context"

	"github.com/Qatr-io/pacwai/internal/models"
)

// Scope is the resolved active context for a scoped request.
type Scope struct {
	Workspace     models.Workspace
	WSRole        string // "admin" | "member" (effective, incl. instance-admin elevation)
	InstanceAdmin bool
}

// IsWSAdmin reports whether the actor may administer the workspace.
func (s *Scope) IsWSAdmin() bool { return s.InstanceAdmin || s.WSRole == models.WSRoleAdmin }

// TeamRole is the effective team role of the actor. A workspace admin acts
// as admin of every team in the workspace (implicit elevation, no row).
func (s *Scope) TeamRole(teamMembership string) string {
	if s.IsWSAdmin() {
		return models.WSRoleAdmin
	}
	return teamMembership
}

// ResolveWorkspace resolves the active workspace for an actor.
//
//   - ref: workspace slug or wsp_ id (from path, header or cookie).
//   - An instance admin may access any workspace (elevated to admin).
//   - A regular user must be a member; otherwise the workspace is reported
//     as NOT FOUND (404) — existence is not revealed across tenants.
func (s *Service) ResolveWorkspace(ctx context.Context, actorID, ref, actorOrgRole string) (*Scope, error) {
	if ref == "" {
		return nil, ErrNoContext.newf("no workspace context provided")
	}
	ws, err := s.GetWorkspaceRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if actorOrgRole == models.OrgRoleAdmin {
		return &Scope{Workspace: *ws, WSRole: models.WSRoleAdmin, InstanceAdmin: true}, nil
	}
	if ws.Status != models.WSStatusActive {
		// Suspended/archived workspaces are invisible to regular members
		// (same 404 as non-members); instance admins keep access above so
		// they can restore the workspace.
		return nil, ErrNotFound.newf("workspace not found")
	}
	role, err := s.WorkspaceMembership(ctx, ws.ID, actorID)
	if err != nil {
		return nil, err
	}
	if role == "" {
		// Do not reveal the workspace exists for non-members.
		return nil, ErrNotFound.newf("workspace not found")
	}
	return &Scope{Workspace: *ws, WSRole: role, InstanceAdmin: false}, nil
}
