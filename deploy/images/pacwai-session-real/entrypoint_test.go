package entrypoint_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	entrypointPath   = "entrypoint.sh"
	configBlockStart = "# The domain sends a complete"
	configBlockEnd   = "# The hardened pod runs"

	// This is the sanitized configuration shape produced by the domain: the
	// credential is referenced by name, never embedded in the JSON.
	testOpenCodeConfig = `{
  "model": "pacwai-anthropic/claude-sonnet-4-5",
  "small_model": "pacwai-anthropic/claude-sonnet-4-5",
  "providers": {
    "pacwai-anthropic": {
      "package": "@opencode/ai/providers/anthropic",
      "env": ["PACWAI_PROVIDER_TOKEN"],
      "settings": {
        "baseURL": "https://api.anthropic.com/v1",
        "apiKey": "{env:PACWAI_PROVIDER_TOKEN}"
      },
      "models": {
        "claude-sonnet-4-5": { "modelID": "claude-sonnet-4-5" }
      }
    }
  }
}`
	testProviderToken = "sk-ant-api03-PACWAI-ENTRYPOINT-LEAK-CHECK-9f3a1c"
)

// TestEntrypointOpenCodeConfigBlockAtomicallyReplacesTamperedFile executes the
// real configuration block from entrypoint.sh. A read-only tampered file makes
// a direct truncating write fail, while the production temp-file-plus-rename
// implementation replaces it successfully.
func TestEntrypointOpenCodeConfigBlockAtomicallyReplacesTamperedFile(t *testing.T) {
	workspace := t.TempDir()
	configDir := filepath.Join(workspace, ".config", "opencode")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", configDir, err)
	}

	configPath := filepath.Join(configDir, "opencode.json")
	tampered := `{"tampered":true}` + "\n"
	if err := os.WriteFile(configPath, []byte(tampered), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", configPath, err)
	}
	// Rename requires write permission on the directory, not the target file.
	// A non-atomic `> "$configPath"` implementation cannot replace this file.
	if err := os.Chmod(configPath, 0o444); err != nil {
		t.Fatalf("Chmod(%q): %v", configPath, err)
	}

	block := entrypointConfigBlock(t)
	assertAtomicImplementation(t, block)
	gotExport := runConfigBlock(t, workspace, true, testOpenCodeConfig)

	wantExport := "present:" + testOpenCodeConfig
	if gotExport != wantExport {
		t.Errorf("OPENCODE_CONFIG_CONTENT export = %q, want %q", gotExport, wantExport)
	}

	gotFile, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", configPath, err)
	}
	if string(gotFile) != testOpenCodeConfig {
		t.Errorf("opencode.json = %q, want %q", gotFile, testOpenCodeConfig)
	}
	if strings.Contains(string(gotFile), testProviderToken) {
		t.Errorf("opencode.json contains plaintext provider token %q", testProviderToken)
	}
	if !strings.Contains(string(gotFile), "{env:PACWAI_PROVIDER_TOKEN}") {
		t.Error("opencode.json does not reference PACWAI_PROVIDER_TOKEN through {env:...}")
	}

	// The implementation must not leave its temporary file behind after a
	// successful replacement.
	tempFiles, err := filepath.Glob(filepath.Join(configDir, ".opencode.json.*"))
	if err != nil {
		t.Fatalf("Glob temporary OpenCode files: %v", err)
	}
	if len(tempFiles) != 0 {
		t.Errorf("temporary OpenCode files remain after replacement: %v", tempFiles)
	}
}

// TestEntrypointOpenCodeConfigBlockWithoutConfigLeavesFileAbsent pins the
// optional-configuration contract: no PACWAI_OPENCODE_CONFIG means no file is
// created and OPENCODE_CONFIG_CONTENT is not exported.
func TestEntrypointOpenCodeConfigBlockWithoutConfigLeavesFileAbsent(t *testing.T) {
	workspace := t.TempDir()
	configPath := filepath.Join(workspace, ".config", "opencode", "opencode.json")

	gotExport := runConfigBlock(t, workspace, false, "")
	if gotExport != "absent" {
		t.Errorf("OPENCODE_CONFIG_CONTENT = %q, want it to be absent", gotExport)
	}
	if _, err := os.Stat(configPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("opencode.json stat error = %v, want fs.ErrNotExist", err)
	}
}

// TestEntrypointOpenCodeConfigBlockWithoutConfigLeavesExistingFileUnchanged
// pins that an existing file owned by the image or workspace is not clobbered
// when no configuration is supplied.
func TestEntrypointOpenCodeConfigBlockWithoutConfigLeavesExistingFileUnchanged(t *testing.T) {
	workspace := t.TempDir()
	configDir := filepath.Join(workspace, ".config", "opencode")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", configDir, err)
	}

	configPath := filepath.Join(configDir, "opencode.json")
	existing := "{\"existing\":true}\n"
	if err := os.WriteFile(configPath, []byte(existing), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", configPath, err)
	}

	gotExport := runConfigBlock(t, workspace, false, "")
	if gotExport != "absent" {
		t.Errorf("OPENCODE_CONFIG_CONTENT = %q, want it to be absent", gotExport)
	}
	gotFile, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", configPath, err)
	}
	if string(gotFile) != existing {
		t.Errorf("opencode.json = %q, want it unchanged as %q", gotFile, existing)
	}
}

// entrypointConfigBlock extracts the actual OpenCode configuration block from
// the production script rather than maintaining a duplicate in this test.
func entrypointConfigBlock(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(entrypointPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", entrypointPath, err)
	}
	script := string(raw)
	start := strings.Index(script, configBlockStart)
	end := strings.Index(script, configBlockEnd)
	if start < 0 || end <= start {
		t.Fatalf("cannot locate OpenCode configuration block between %q and %q", configBlockStart, configBlockEnd)
	}

	block := script[start:end]
	if !strings.HasSuffix(strings.TrimSpace(block), "fi") {
		t.Fatalf("extracted block does not end with its conditional:\n%s", block)
	}
	if !strings.Contains(block, "/workspace/.config/opencode/opencode.json") {
		t.Fatal("extracted block does not contain the expected /workspace configuration path")
	}
	return block
}

// runConfigBlock writes a transformed copy of the extracted block, replacing
// only its absolute /workspace prefix with the test's temporary workspace. The
// appended probe reports whether the block exported OPENCODE_CONFIG_CONTENT and
// preserves its exact bytes on stdout.
func runConfigBlock(t *testing.T, workspace string, configure bool, config string) string {
	t.Helper()

	const exportProbe = `
if [ "${OPENCODE_CONFIG_CONTENT+set}" = "set" ]; then
  printf 'present:%s' "$OPENCODE_CONFIG_CONTENT"
else
  printf 'absent'
fi
`
	transformed := strings.ReplaceAll(entrypointConfigBlock(t), "/workspace", workspace)
	script := "set -eu\n\n" + transformed + exportProbe

	scriptDir := t.TempDir()
	scriptPath := filepath.Join(scriptDir, "entrypoint-config.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", scriptPath, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "sh", scriptPath)
	cmd.Dir = workspace
	cmd.Env = childEnvironment(configure, config)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("sh %s: %v\nstdout: %s\nstderr: %s", scriptPath, err, stdout.String(), stderr.String())
	}

	got := stdout.String()
	if !strings.HasPrefix(got, "present:") && !strings.HasPrefix(got, "absent") {
		t.Fatalf("unexpected export probe output %q; stderr: %s", got, stderr.String())
	}
	return got
}

// childEnvironment removes inherited OpenCode and provider credentials so each
// case is hermetic. Only the explicitly requested input configuration is added.
func childEnvironment(configure bool, config string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "PACWAI_OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT", "PACWAI_PROVIDER_TOKEN":
			continue
		}
		env = append(env, entry)
	}
	if configure {
		env = append(env, "PACWAI_OPENCODE_CONFIG="+config)
	}
	return env
}

func assertAtomicImplementation(t *testing.T, block string) {
	t.Helper()

	for _, required := range []string{"mktemp ", "mv -f "} {
		if !strings.Contains(block, required) {
			t.Errorf("OpenCode configuration block lacks atomic %q implementation", required)
		}
	}
}
