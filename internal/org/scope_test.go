package org

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestScopeIsWSAdmin(t *testing.T) {
	cases := []struct {
		name    string
		scope   Scope
		want    bool
	}{
		{"member is not admin", Scope{WSRole: models.WSRoleMember}, false},
		{"ws admin", Scope{WSRole: models.WSRoleAdmin}, true},
		{"instance admin elevates", Scope{WSRole: models.WSRoleMember, InstanceAdmin: true}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.scope.IsWSAdmin(); got != c.want {
				t.Fatalf("IsWSAdmin() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestScopeTeamRole(t *testing.T) {
	s := Scope{WSRole: models.WSRoleMember}
	if got := s.TeamRole(models.WSRoleAdmin); got != models.WSRoleAdmin {
		t.Fatalf("member with team admin = %q, want %q", got, models.WSRoleAdmin)
	}
	if got := s.TeamRole(models.WSRoleMember); got != models.WSRoleMember {
		t.Fatalf("member with team member = %q, want %q", got, models.WSRoleMember)
	}
	if got := s.TeamRole(""); got != "" {
		t.Fatalf("member outside team = %q, want \"\"", got)
	}
	// Workspace admin is implicitly admin of every team.
	wsAdmin := Scope{WSRole: models.WSRoleAdmin}
	if got := wsAdmin.TeamRole(""); got != models.WSRoleAdmin {
		t.Fatalf("ws admin outside team = %q, want %q", got, models.WSRoleAdmin)
	}
	instAdmin := Scope{WSRole: models.WSRoleMember, InstanceAdmin: true}
	if got := instAdmin.TeamRole(""); got != models.WSRoleAdmin {
		t.Fatalf("instance admin outside team = %q, want %q", got, models.WSRoleAdmin)
	}
}

func TestErrorHTTPStatus(t *testing.T) {
	cases := []struct {
		e    *Error
		want int
	}{
		{&Error{Kind: ErrNotFound}, 404},
		{&Error{Kind: ErrNoContext}, 409},
		{&Error{Kind: ErrConflict}, 409},
		{&Error{Kind: ErrInvalid}, 422},
		{&Error{Kind: ErrForbidden}, 403},
	}
	for _, c := range cases {
		if got := c.e.HTTPStatus(); got != c.want {
			t.Fatalf("kind %v -> %d, want %d", c.e.Kind, got, c.want)
		}
	}
}
