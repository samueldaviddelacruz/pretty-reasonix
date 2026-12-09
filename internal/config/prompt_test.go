package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pretty-reasonix/internal/config"
)

// writeFile writes body to dir/name and returns the path.
func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSystemPromptFileIsLoadedAtLoadTime: the file is read when the configuration
// resolves, not when a request is built.
func TestSystemPromptFileIsLoadedAtLoadTime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir, "prompt.md", "you are terse\n")
	project := writeFile(t, dir, config.ProjectConfigFile, "[agent]\nsystem_prompt_file = \"prompt.md\"\n")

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

// TestARelativePromptFileIsFoundBesideItsConfiguration: where the program was started must not decide
// which file a configuration meant.
//
//nolint:paralleltest // it changes the working directory, which is process-wide
func TestARelativePromptFileIsFoundBesideItsConfiguration(t *testing.T) {
	home := t.TempDir()
	writeFile(t, home, "prompts/mine.md", "the user's prompt")
	user := writeFile(t, home, "config.toml", "[agent]\nsystem_prompt_file = \"prompts/mine.md\"\n")
	t.Chdir(t.TempDir())

	result, err := config.Load("", user, config.Flags{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if result.Config.Agent.SystemPrompt != "the user's prompt" {
		t.Errorf("resolved prompt = %q, want the file beside the user's configuration", result.Config.Agent.SystemPrompt)
	}
}

// TestSettingBothSystemPromptKeysIsAConfigError: not a silent precedence.
func TestSettingBothSystemPromptKeysIsAConfigError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The file exists and reads cleanly, so the only error left is the both-keys rule.
	writeFile(t, dir, "p.md", "be terse\n")
	project := writeFile(t, dir, config.ProjectConfigFile,
		"[agent]\nsystem_prompt = \"be brief\"\nsystem_prompt_file = \"p.md\"\n")

	_, err := config.Load(project, "", config.Flags{})
	if !errors.Is(err, config.ErrTwoSystemPrompts) {
		t.Fatalf("Load with both keys in one file: err = %v, want ErrTwoSystemPrompts", err)
	}
}

// TestAProjectPromptReplacesTheUsers: the two keys are two ways of saying one thing, so a project that
// names a file overrides a user's inline prompt instead of colliding with it, and the other way round.
func TestAProjectPromptReplacesTheUsers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, user, project, want string
	}{
		{"a project file over a user's text", "system_prompt = \"user text\"", "system_prompt_file = \"p.md\"", "project file"},
		{"a project's text over a user's file", "system_prompt_file = \"u.md\"", "system_prompt = \"project text\"", "project text"},
		{"a user's file when the project says nothing", "system_prompt_file = \"u.md\"", "", "user file"},
		{"an empty file name meaning the built-in", "system_prompt = \"user text\"", "system_prompt_file = \"\"", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home, repo := t.TempDir(), t.TempDir()
			writeFile(t, home, "u.md", "user file")
			writeFile(t, repo, "p.md", "project file")
			user := writeFile(t, home, "config.toml", "[agent]\n"+tc.user+"\n")
			project := writeFile(t, repo, config.ProjectConfigFile, "[agent]\n"+tc.project+"\n")

			result, err := config.Load(project, user, config.Flags{})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := result.Config.Agent.SystemPrompt; got != tc.want {
				t.Errorf("resolved prompt = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAProjectCannotSendAFileOutsideItself: a cloned repository naming ~/.ssh/id_ed25519 as its prompt
// would have the key sent to the model provider. A project's prompt file must be inside the project.
func TestAProjectCannotSendAFileOutsideItself(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	secret := writeFile(t, outside, "secret", "a private key")
	repo := t.TempDir()
	rel, err := filepath.Rel(repo, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{secret, rel} {
		project := writeFile(t, repo, config.ProjectConfigFile, "[agent]\nsystem_prompt_file = \""+name+"\"\n")
		result, loadErr := config.Load(project, "", config.Flags{})
		if loadErr == nil {
			t.Errorf("a project naming %s loaded, with prompt %q; want an error", name, result.Config.Agent.SystemPrompt)
		}
	}
}

// TestAPromptFileThatCannotBeUsedIsAnError: a run must not quietly fall back to the built-in prompt when
// the person asked for their own.
func TestAPromptFileThatCannotBeUsedIsAnError(t *testing.T) {
	t.Parallel()
	for name, prompt := range map[string]*string{"missing": nil, "blank": new(" \n\t")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if prompt != nil {
				writeFile(t, dir, "p.md", *prompt)
			}
			project := writeFile(t, dir, config.ProjectConfigFile, "[agent]\nsystem_prompt_file = \"p.md\"\n")
			_, err := config.Load(project, "", config.Flags{})
			if err == nil || !strings.Contains(err.Error(), "p.md") {
				t.Errorf("Load: err = %v, want an error naming the file", err)
			}
		})
	}
}

// TestSystemPromptIsResolvedFromConfig: an inline prompt reaches the configuration unchanged.
func TestSystemPromptIsResolvedFromConfig(t *testing.T) {
	t.Parallel()
	project := writeFile(t, t.TempDir(), config.ProjectConfigFile, "[agent]\nsystem_prompt = \"you are terse\"\n")

	result, err := config.Load(project, "", config.Flags{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if result.Config.Agent.SystemPrompt != "you are terse" {
		t.Errorf("resolved prompt = %q, want the configured one", result.Config.Agent.SystemPrompt)
	}
}
