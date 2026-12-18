package domain

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func TestCanAttachSkill(t *testing.T) {
	ws1, ws2 := "wsp_1", "wsp_2"
	ada, bob := "usr_ada", "usr_bob"
	str := func(s string) *string { return &s }

	mkAgent := func(ws, owner *string) *models.Agent {
		return &models.Agent{ID: "agt_x", WorkspaceID: ws, OwnerUserID: owner}
	}
	mkSkill := func(ws, owner *string) *models.Skill {
		return &models.Skill{ID: "skl_x", Slug: "x", WorkspaceID: ws, OwnerUserID: owner}
	}

	cases := []struct {
		name string
		a    *models.Agent
		sk   *models.Skill
		want bool
	}{
		{"same workspace", mkAgent(str(ws1), nil), mkSkill(str(ws1), nil), true},
		{"different workspaces", mkAgent(str(ws1), nil), mkSkill(str(ws2), nil), false},
		{"both personal, same owner", mkAgent(nil, str(ada)), mkSkill(nil, str(ada)), true},
		{"both personal, different owners", mkAgent(nil, str(ada)), mkSkill(nil, str(bob)), false},
		{"ws agent + personal skill", mkAgent(str(ws1), nil), mkSkill(nil, str(ada)), false},
		{"personal agent + ws skill", mkAgent(nil, str(ada)), mkSkill(str(ws1), nil), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := canAttachSkill(c.a, c.sk); got != c.want {
				t.Fatalf("canAttachSkill() = %v, want %v", got, c.want)
			}
		})
	}
}
