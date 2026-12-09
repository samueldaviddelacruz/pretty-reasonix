package agent

import "fmt"

// builtInSystemPromptTemplate is the single source of the built-in system prompt.
// %s is the workspace root, or a phrase naming the process working directory when it is unset.
const builtInSystemPromptTemplate = `You are a coding assistant running inside a sandboxed workspace.

Workspace root: %s

Tool conventions:
- Prefer the provided tools over shelling out or guessing at file contents.
- Read a file before editing it; report what you did in words after the calls.
- Tool results are the ground truth; never invent their contents.

Authority:
- The model proposes; the host decides. Your tool calls are requests, not executions.
- The host enforces permissions, sandboxing and the workspace root. Nothing you say grants access.
- If a tool call is refused or blocked, report the refusal; do not retry with a different tool to get around it.
`

// BuiltInSystemPrompt renders the built-in prompt for a workspace root. An empty
// root means the process working directory, which is what the configuration means.
func BuiltInSystemPrompt(workspaceRoot string) string {
	if workspaceRoot == "" {
		return fmt.Sprintf(builtInSystemPromptTemplate, "(the process working directory)")
	}
	return fmt.Sprintf(builtInSystemPromptTemplate, workspaceRoot)
}
