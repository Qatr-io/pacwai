// Pure-function tests for the provider model catalog contract
// (docs/provider-models-plan.md): normalizeProviderModels trims IDs, rejects
// invalid catalogs, clears defaults on disabled entries and derives the
// default from models.ModelProvider.DefaultModel.
//
// No database is required: these exercise the validation and normalization
// rules shared by every read path (Get, List, effective views, the
// administration endpoint and the OpenCode config builder).
package domain

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
	"github.com/Qatr-io/pacwai/internal/org"
)

// pmModel builds one catalog entry.
func pmModel(id string, enabled, isDefault bool) models.ProviderModel {
	return models.ProviderModel{ID: id, Enabled: enabled, IsDefault: isDefault}
}

func TestNormalizeProviderModelsTrimsIDsAndPreservesOrder(t *testing.T) {
	in := []models.ProviderModel{
		pmModel("  claude-sonnet-4-5  ", true, false),
		pmModel("gpt-5", true, true),
		pmModel("\tllama-3-70b\n", false, false),
		pmModel("mistral-large", true, false),
	}
	want := []models.ProviderModel{
		pmModel("claude-sonnet-4-5", true, false),
		pmModel("gpt-5", true, true),
		pmModel("llama-3-70b", false, false),
		pmModel("mistral-large", true, false),
	}
	got, err := normalizeProviderModels(in)
	if err != nil {
		t.Fatalf("normalizeProviderModels: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
	}
}

func TestNormalizeProviderModelsRejectsInvalidIDs(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"\t\n",
		"#",
		"#claude-sonnet",
		"claude-sonnet#",
		"claude#sonnet#4",
		"gpt\n4",
		"claude\x00sonnet",
		"model\tname",
		"claude\u007f-sonnet",
		"claude\u001b[31m",
	}
	for _, id := range invalid {
		t.Run(fmt.Sprintf("%q", id), func(t *testing.T) {
			got, err := normalizeProviderModels([]models.ProviderModel{pmModel(id, true, true)})
			if err == nil {
				t.Fatalf("normalizeProviderModels accepted model ID %q, got %#v", id, got)
			}
			pgRequireErrKind(t, err, org.ErrInvalid, fmt.Sprintf("model ID %q", id))
		})
	}
}

func TestNormalizeProviderModelsRejectsExactDuplicateIDs(t *testing.T) {
	tests := []struct {
		name string
		in   []models.ProviderModel
	}{
		{
			name: "identical duplicates are rejected",
			in: []models.ProviderModel{
				pmModel("gpt-5", true, false),
				pmModel("gpt-5", true, false),
			},
		},
		{
			name: "whitespace variants are rejected after trimming",
			in: []models.ProviderModel{
				pmModel(" gpt-5 ", true, false),
				pmModel("gpt-5", true, false),
			},
		},
		{
			name: "conflicting duplicate flags are rejected",
			in: []models.ProviderModel{
				pmModel("gpt-5", true, true),
				pmModel("\tgpt-5\n", false, false),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeProviderModels(tt.in)
			if err == nil {
				t.Fatalf("normalizeProviderModels accepted duplicate IDs, got %#v", got)
			}
			pgRequireErrKind(t, err, org.ErrInvalid, "duplicate model IDs")
		})
	}

	t.Run("case remains significant", func(t *testing.T) {
		in := []models.ProviderModel{pmModel("gpt-5", true, false), pmModel("GPT-5", true, false)}
		want := []models.ProviderModel{pmModel("gpt-5", true, true), pmModel("GPT-5", true, false)}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels treated case-insensitive IDs as duplicates: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
	})
}

func TestNormalizeProviderModelsEnforcesCatalogSizeLimits(t *testing.T) {
	validEntries := func(n int) []models.ProviderModel {
		out := make([]models.ProviderModel, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, pmModel(fmt.Sprintf("model-%03d", i), true, i == 0))
		}
		return out
	}
	validRunes := strings.Repeat("é", 128) // 256 UTF-8 bytes.
	if len(validRunes) != 256 {
		t.Fatalf("test fixture is %d bytes, want 256", len(validRunes))
	}

	tests := []struct {
		name    string
		in      []models.ProviderModel
		wantErr bool
	}{
		{
			name: "512 entries are valid",
			in:   validEntries(512),
		},
		{
			name:    "more than 512 entries are rejected",
			in:      validEntries(513),
			wantErr: true,
		},
		{
			name: "a 256-byte ID is valid after trimming",
			in: []models.ProviderModel{
				pmModel(" \t"+validRunes+"\n ", true, true),
			},
		},
		{
			name: "an ID longer than 256 bytes is rejected",
			in: []models.ProviderModel{
				pmModel(strings.Repeat("a", 257), true, true),
			},
			wantErr: true,
		},
		{
			name: "byte length not rune count controls the ID limit",
			in: []models.ProviderModel{
				pmModel(strings.Repeat("é", 129), true, true),
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeProviderModels(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("normalizeProviderModels accepted an over-limit catalog, got %d entries", len(got))
				}
				pgRequireErrKind(t, err, org.ErrInvalid, "catalog size limit")
				return
			}
			if err != nil {
				t.Fatalf("normalizeProviderModels rejected a valid catalog: %v", err)
			}
			if len(got) != len(tt.in) {
				t.Errorf("normalizeProviderModels() returned %d entries, want %d", len(got), len(tt.in))
			}
		})
	}
}

func TestNormalizeProviderModelsDefaultRules(t *testing.T) {
	t.Run("one explicit enabled default wins even when it is not first", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", true, false),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", true, false),
		}
		want := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", true, false),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", true, false),
		}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
	})

	t.Run("multiple explicit enabled defaults are rejected", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", true, true),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", true, false),
		}
		got, err := normalizeProviderModels(in)
		if err == nil {
			t.Fatalf("normalizeProviderModels accepted multiple enabled defaults, got %#v", got)
		}
		pgRequireErrKind(t, err, org.ErrInvalid, "multiple enabled explicit defaults")
	})

	t.Run("disabled explicit defaults do not count as multiple enabled defaults", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, true),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", false, true),
		}
		want := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, false),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", false, false),
		}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
	})

	t.Run("a disabled explicit default is cleared and the first enabled model wins", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, true),
			pmModel("gpt-5", true, false),
			pmModel("llama-3-70b", true, false),
		}
		want := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, false),
			pmModel("gpt-5", true, true),
			pmModel("llama-3-70b", true, false),
		}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
		if p := (models.ModelProvider{Models: got}); p.DefaultModel() != "gpt-5" {
			t.Errorf("DefaultModel() = %q, want %q", p.DefaultModel(), "gpt-5")
		}
	})

	t.Run("no explicit enabled default falls back to the first enabled model", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", true, false),
			pmModel("gpt-5", true, false),
		}
		want := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", true, true),
			pmModel("gpt-5", true, false),
		}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
	})

	t.Run("disabling every model clears every default flag", func(t *testing.T) {
		in := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, false),
			pmModel("gpt-5", false, true),
		}
		want := []models.ProviderModel{
			pmModel("claude-sonnet-4-5", false, false),
			pmModel("gpt-5", false, false),
		}
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("normalizeProviderModels() = %#v,\n\twant %#v", got, want)
		}
		if p := (models.ModelProvider{Models: got}); p.DefaultModel() != "" {
			t.Errorf("DefaultModel() = %q, want an empty default", p.DefaultModel())
		}
	})
}

func TestNormalizeProviderModelsEmptyCatalog(t *testing.T) {
	// An empty catalog is valid: a provider may exist before anyone has added
	// a model, and a keyless gateway may expose nothing.
	for _, in := range [][]models.ProviderModel{nil, {}} {
		got, err := normalizeProviderModels(in)
		if err != nil {
			t.Fatalf("normalizeProviderModels(%#v): %v", in, err)
		}
		if len(got) != 0 {
			t.Errorf("normalizeProviderModels(%#v) = %#v, want an empty catalog", in, got)
		}
		if p := (models.ModelProvider{Models: got}); p.DefaultModel() != "" {
			t.Errorf("DefaultModel() = %q for an empty catalog, want an empty default", p.DefaultModel())
		}
	}
}

func TestModelProviderDefaultModel(t *testing.T) {
	tests := []struct {
		name   string
		models []models.ProviderModel
		want   string
	}{
		{
			name:   "an enabled default wins wherever it sits",
			models: []models.ProviderModel{pmModel("claude-sonnet-4-5", true, false), pmModel("gpt-5", true, true)},
			want:   "gpt-5",
		},
		{
			name:   "the first enabled model is the default when none is flagged",
			models: []models.ProviderModel{pmModel("claude-sonnet-4-5", true, false), pmModel("gpt-5", true, false)},
			want:   "claude-sonnet-4-5",
		},
		{
			name:   "a disabled default is ignored in favor of the first enabled model",
			models: []models.ProviderModel{pmModel("claude-sonnet-4-5", false, true), pmModel("gpt-5", true, false), pmModel("llama-3-70b", true, false)},
			want:   "gpt-5",
		},
		{
			name:   "disabled leading models are skipped",
			models: []models.ProviderModel{pmModel("claude-sonnet-4-5", false, false), pmModel("gpt-5", false, false), pmModel("llama-3-70b", true, false)},
			want:   "llama-3-70b",
		},
		{
			name:   "no default when every model is disabled",
			models: []models.ProviderModel{pmModel("claude-sonnet-4-5", false, false), pmModel("gpt-5", false, true)},
			want:   "",
		},
		{
			name:   "no default for an empty catalog",
			models: nil,
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := models.ModelProvider{Models: tt.models}
			if got := p.DefaultModel(); got != tt.want {
				t.Errorf("DefaultModel() = %q, want %q", got, tt.want)
			}
		})
	}
}
