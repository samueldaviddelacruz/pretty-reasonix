package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pretty-reasonix/internal/config"
)

// TestSystemPromptFileIsLoadedAtLoadTime: the file is read when the configuration
// resolves, not when a request is built.
func TestSystemPromptFileIsLoadedAtLoadTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptPath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte("you are terse\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, config.ProjectConfigFile)
	if err := os.WriteFile(project, []byte("[agent]\nsystem_prompt_file = \""+promptPath+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := config.Load(project, "", config.Flags{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if result.Config.Agent.SystemPrompt != "you are terse\n" {
		t.Errorf("resolved prompt = %q, want the file's contents", result.Config.Agent.SystemPrompt)
	}
	if result.Config.Agent.SystemPromptFile != "" {
		t.Errorf("system_prompt_file survived resolution: %q", result.Config.Agent.SystemPromptFile)
	}
}

// TestSettingBothSystemPromptKeysIsAConfigError: not a silent precedence.
func TestSettingBothSystemPromptKeysIsAConfigError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, config.ProjectConfigFile)
	// The file must exist and read cleanly: the only error allowed is the both-keys rule,
	// so this test cannot pass because the path is unreadable.
	promptPath := filepath.Join(dir, "p.md")
	if err := os.WriteFile(promptPath, []byte("be terse\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "[agent]\nsystem_prompt = \"be brief\"\nsystem_prompt_file = \"" + promptPath + "\"\n"
	if err := os.WriteFile(project, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := config.Load(project, "", config.Flags{})
	if err == nil {
		t.Fatal("Load with both keys set: want a config error")
	}
	if !strings.Contains(err.Error(), "system_prompt") {
		t.Errorf("error %q does not name the offending keys", err)
	}
}

// TestSystemPromptReplacesTheBuiltInPrompt: the config's prompt is what the
// controller is handed.
func TestSystemPromptReplacesTheBuiltInPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, config.ProjectConfigFile)
	body := "[agent]\nsystem_prompt = \"you are terse\"\n"
	if err := os.WriteFile(project, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := config.Load(project, "", config.Flags{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if result.Config.Agent.SystemPrompt != "you are terse" {
		t.Errorf("resolved prompt = %q, want the configured one", result.Config.Agent.SystemPrompt)
	}
}
