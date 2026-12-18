package domain

import (
	"testing"

	"github.com/Qatr-io/pacwai/internal/models"
)

// specArtifactKeys pins the S4 spec's required artifact key per stage. It is
// written out independently of the engine's artifactRequired map so the
// tests pin the contract, not a copy of the implementation.
var specArtifactKeys = map[string]string{
	models.StageIdeate:  "specification_md",
	models.StagePlan:    "plan_md",
	models.StageExecute: "summary",
	models.StageReview:  "summary",
	models.StageMerge:   "summary",
}

// TestValidateArtifact covers the stage-output contract: every stage in
// models.Stages requires its one non-empty string key (specArtifactKeys).
// Per stage: a valid artifact passes; a missing key, an empty or
// whitespace-only value, a non-string value (float64, nil, map) and a nil
// output map all fail. A stage outside models.Stages has no schema and must
// fail even with a well-formed output.
func TestValidateArtifact(t *testing.T) {
	for _, stage := range models.Stages {
		key := specArtifactKeys[stage]
		t.Run(stage, func(t *testing.T) {
			t.Run("valid artifact", func(t *testing.T) {
				out := map[string]any{key: "# Result\nDone."}
				if err := validateArtifact(stage, out); err != nil {
					t.Errorf("validateArtifact(%q, valid) = %v, want nil", stage, err)
				}
			})
			t.Run("missing key", func(t *testing.T) {
				// An unrelated key must not satisfy the stage schema.
				out := map[string]any{"unrelated": "x"}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, missing %q) = nil, want error", stage, key)
				}
			})
			t.Run("empty string", func(t *testing.T) {
				out := map[string]any{key: ""}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, empty string) = nil, want error", stage)
				}
			})
			t.Run("whitespace-only", func(t *testing.T) {
				out := map[string]any{key: " \t\n "}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, whitespace-only) = nil, want error", stage)
				}
			})
			t.Run("float64 value", func(t *testing.T) {
				out := map[string]any{key: 42.0}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, float64) = nil, want error", stage)
				}
			})
			t.Run("nil value", func(t *testing.T) {
				out := map[string]any{key: nil}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, nil value) = nil, want error", stage)
				}
			})
			t.Run("map value", func(t *testing.T) {
				out := map[string]any{key: map[string]any{"nested": "x"}}
				if err := validateArtifact(stage, out); err == nil {
					t.Errorf("validateArtifact(%q, map) = nil, want error", stage)
				}
			})
			t.Run("nil output map", func(t *testing.T) {
				if err := validateArtifact(stage, nil); err == nil {
					t.Errorf("validateArtifact(%q, nil output) = nil, want error", stage)
				}
			})
		})
	}
	t.Run("unknown stage", func(t *testing.T) {
		// "deploy" is not in models.Stages: no schema exists, so even a
		// well-formed output must be rejected.
		out := map[string]any{"summary": "x"}
		if err := validateArtifact("deploy", out); err == nil {
			t.Error(`validateArtifact("deploy", ...) = nil, want error`)
		}
	})
}

// TestArtifactRequiredCoverage pins the schema table itself: exactly one
// entry per stage in models.Stages, no entries for unknown stages, and the
// required keys match the spec.
func TestArtifactRequiredCoverage(t *testing.T) {
	if len(artifactRequired) != len(models.Stages) {
		t.Errorf("artifactRequired has %d entries, want %d (one per stage)",
			len(artifactRequired), len(models.Stages))
	}
	for _, stage := range models.Stages {
		keys, ok := artifactRequired[stage]
		if !ok {
			t.Errorf("artifactRequired has no entry for stage %q", stage)
			continue
		}
		if len(keys) != 1 || keys[0] != specArtifactKeys[stage] {
			t.Errorf("artifactRequired[%q] = %v, want [%q]", stage, keys, specArtifactKeys[stage])
		}
	}
	for stage := range artifactRequired {
		known := false
		for _, st := range models.Stages {
			if st == stage {
				known = true
				break
			}
		}
		if !known {
			t.Errorf("artifactRequired has an extra entry for unknown stage %q", stage)
		}
	}
}

// TestRoleSatisfies covers the full (role, min_approver_role floor) matrix:
// maintainer clears any floor; developer clears the nil and developer
// floors; viewer clears only the nil floor; empty and unknown roles clear
// nothing, including the nil floor.
func TestRoleSatisfies(t *testing.T) {
	dev := models.ProjRoleDeveloper
	mnt := models.ProjRoleMaintainer
	cases := []struct {
		name    string
		role    string
		minRole *string
		want    bool
	}{
		{"maintainer, no floor", models.ProjRoleMaintainer, nil, true},
		{"maintainer, developer floor", models.ProjRoleMaintainer, &dev, true},
		{"maintainer, maintainer floor", models.ProjRoleMaintainer, &mnt, true},
		{"developer, no floor", models.ProjRoleDeveloper, nil, true},
		{"developer, developer floor", models.ProjRoleDeveloper, &dev, true},
		{"developer, maintainer floor", models.ProjRoleDeveloper, &mnt, false},
		{"viewer, no floor", models.ProjRoleViewer, nil, true},
		{"viewer, developer floor", models.ProjRoleViewer, &dev, false},
		{"viewer, maintainer floor", models.ProjRoleViewer, &mnt, false},
		{"empty role, no floor", "", nil, false},
		{"empty role, developer floor", "", &dev, false},
		{"empty role, maintainer floor", "", &mnt, false},
		{"unknown role, no floor", "boss", nil, false},
		{"unknown role, developer floor", "boss", &dev, false},
		{"unknown role, maintainer floor", "boss", &mnt, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := roleSatisfies(c.role, c.minRole); got != c.want {
				t.Errorf("%s: roleSatisfies(%q, floor %q) = %v, want %v",
					c.name, c.role, orRole(c.minRole), got, c.want)
			}
		})
	}
}

// TestBoolOr pins the NULL→default collapse for policy booleans: nil falls
// back to the default; an explicit value (true or false) always wins.
func TestBoolOr(t *testing.T) {
	tr, fl := true, false
	cases := []struct {
		name string
		v    *bool
		def  bool
		want bool
	}{
		{"nil falls back to true default", nil, true, true},
		{"nil falls back to false default", nil, false, false},
		{"explicit true overrides false default", &tr, false, true},
		{"explicit false overrides true default", &fl, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := boolOr(c.v, c.def); got != c.want {
				t.Errorf("%s: boolOr() = %v, want %v", c.name, got, c.want)
			}
		})
	}
}

// TestIntOr pins the NULL→default collapse for policy integers: nil falls
// back to the default; an explicit value (including zero) always wins.
func TestIntOr(t *testing.T) {
	zero, two := 0, 2
	cases := []struct {
		name string
		v    *int
		def  int
		want int
	}{
		{"nil falls back to default", nil, 3, 3},
		{"explicit zero overrides default", &zero, 3, 0},
		{"explicit value overrides default", &two, 3, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := intOr(c.v, c.def); got != c.want {
				t.Errorf("%s: intOr() = %d, want %d", c.name, got, c.want)
			}
		})
	}
}

// TestStageIndex pins the stage ordering: the five stages of models.Stages
// map to 0..4 in order; anything else (empty, unknown, case/space variants)
// maps to -1.
func TestStageIndex(t *testing.T) {
	for i, stage := range models.Stages {
		if got := stageIndex(stage); got != i {
			t.Errorf("stageIndex(%q) = %d, want %d", stage, got, i)
		}
	}
	for _, unknown := range []string{"", "deploy", "Ideate", "merge ", "MERGE"} {
		if got := stageIndex(unknown); got != -1 {
			t.Errorf("stageIndex(%q) = %d, want -1", unknown, got)
		}
	}
}

// TestOrRole pins the human-readable floor label used in the forbidden
// error: a nil floor reads as "member", a set floor reads as itself.
func TestOrRole(t *testing.T) {
	if got := orRole(nil); got != "member" {
		t.Errorf("orRole(nil) = %q, want %q", got, "member")
	}
	for _, role := range []string{models.ProjRoleDeveloper, models.ProjRoleMaintainer} {
		if got := orRole(&role); got != role {
			t.Errorf("orRole(%q) = %q, want %q", role, got, role)
		}
	}
}
