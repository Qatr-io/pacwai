package domain

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

func providerScopeString(value string) *string {
	return &value
}

func TestProviderScopeValidAndRank(t *testing.T) {
	tests := []struct {
		name      string
		scope     models.ProviderScope
		wantValid bool
		wantRank  int
		wantName  string
	}{
		{
			name:      "all nil is instance scope",
			scope:     models.ProviderScope{},
			wantValid: true,
			wantRank:  0,
			wantName:  models.ProviderScopeInstance,
		},
		{
			name:      "workspace is rank one",
			scope:     models.ProviderScope{WorkspaceID: providerScopeString("workspace-1")},
			wantValid: true,
			wantRank:  1,
			wantName:  models.ProviderScopeWorkspace,
		},
		{
			name:      "project is rank two",
			scope:     models.ProviderScope{ProjectID: providerScopeString("project-1")},
			wantValid: true,
			wantRank:  2,
			wantName:  models.ProviderScopeProject,
		},
		{
			name:      "user is rank three",
			scope:     models.ProviderScope{OwnerUserID: providerScopeString("user-1")},
			wantValid: true,
			wantRank:  3,
			wantName:  models.ProviderScopeUser,
		},
		{
			name: "workspace and project are incompatible",
			scope: models.ProviderScope{
				WorkspaceID: providerScopeString("workspace-1"),
				ProjectID:   providerScopeString("project-1"),
			},
			wantValid: false,
		},
		{
			name: "workspace and user are incompatible",
			scope: models.ProviderScope{
				WorkspaceID: providerScopeString("workspace-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			wantValid: false,
		},
		{
			name: "project and user are incompatible",
			scope: models.ProviderScope{
				ProjectID:   providerScopeString("project-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			wantValid: false,
		},
		{
			name: "all scope columns are incompatible",
			scope: models.ProviderScope{
				WorkspaceID: providerScopeString("workspace-1"),
				ProjectID:   providerScopeString("project-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			wantValid: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.scope.Valid(); got != tt.wantValid {
				t.Fatalf("ProviderScope.Valid() = %t, want %t", got, tt.wantValid)
			}
			if !tt.wantValid {
				return
			}
			if got := tt.scope.Rank(); got != tt.wantRank {
				t.Fatalf("ProviderScope.Rank() = %d, want %d", got, tt.wantRank)
			}
			if got := tt.scope.Name(); got != tt.wantName {
				t.Fatalf("ProviderScope.Name() = %q, want %q", got, tt.wantName)
			}
		})
	}
}

func TestOverrideInContext(t *testing.T) {
	context := ProviderContext{
		UserID:      "user-1",
		WorkspaceID: "workspace-1",
		ProjectID:   "project-1",
	}

	tests := []struct {
		name     string
		override models.ModelProviderKeyOverride
		want     bool
	}{
		{
			name:     "instance override matches any context",
			override: models.ModelProviderKeyOverride{},
			want:     true,
		},
		{
			name: "exact workspace override matches",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-1"),
			},
			want: true,
		},
		{
			name: "exact project override matches",
			override: models.ModelProviderKeyOverride{
				ProjectID: providerScopeString("project-1"),
			},
			want: true,
		},
		{
			name: "exact user override matches",
			override: models.ModelProviderKeyOverride{
				OwnerUserID: providerScopeString("user-1"),
			},
			want: true,
		},
		{
			name: "cross-user override is rejected",
			override: models.ModelProviderKeyOverride{
				OwnerUserID: providerScopeString("user-2"),
			},
			want: false,
		},
		{
			name: "cross-project override is rejected",
			override: models.ModelProviderKeyOverride{
				ProjectID: providerScopeString("project-2"),
			},
			want: false,
		},
		{
			name: "cross-workspace override is rejected",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-2"),
			},
			want: false,
		},
		{
			name: "workspace and project override is incompatible",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-1"),
				ProjectID:   providerScopeString("project-1"),
			},
			want: false,
		},
		{
			name: "workspace and user override is incompatible",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			want: false,
		},
		{
			name: "project and user override is incompatible",
			override: models.ModelProviderKeyOverride{
				ProjectID:   providerScopeString("project-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			want: false,
		},
		{
			name: "all override columns are incompatible",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-1"),
				ProjectID:   providerScopeString("project-1"),
				OwnerUserID: providerScopeString("user-1"),
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := overrideInContext(tt.override, context); got != tt.want {
				t.Fatalf("overrideInContext() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestOScopeRankMatchesProviderScopeRank(t *testing.T) {
	tests := []struct {
		name     string
		override models.ModelProviderKeyOverride
		scope    models.ProviderScope
	}{
		{
			name:     "instance",
			override: models.ModelProviderKeyOverride{},
			scope:    models.ProviderScope{},
		},
		{
			name: "workspace",
			override: models.ModelProviderKeyOverride{
				WorkspaceID: providerScopeString("workspace-1"),
			},
			scope: models.ProviderScope{
				WorkspaceID: providerScopeString("workspace-1"),
			},
		},
		{
			name: "project",
			override: models.ModelProviderKeyOverride{
				ProjectID: providerScopeString("project-1"),
			},
			scope: models.ProviderScope{
				ProjectID: providerScopeString("project-1"),
			},
		},
		{
			name: "user",
			override: models.ModelProviderKeyOverride{
				OwnerUserID: providerScopeString("user-1"),
			},
			scope: models.ProviderScope{
				OwnerUserID: providerScopeString("user-1"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := oScopeRank(&tt.override), tt.scope.Rank(); got != want {
				t.Fatalf("oScopeRank() = %d, want ProviderScope.Rank() = %d", got, want)
			}
		})
	}
}
