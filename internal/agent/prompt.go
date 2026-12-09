package agent

import "fmt"

// builtInSystemPromptTemplate is the one place the built-in system prompt is written. %s is the workspace
// root. It says only what is true of the program today: the tools are confined to the workspace by the
// host, and there is no shell or OS sandbox yet to describe.
//
// It is the first message of every request and must not change during a session, or every turn would
// pay for the whole prefix again: nothing that varies by turn (a time, a count, the policy) belongs here.
// The per-turn policy is its own message (Policy.Block).
const builtInSystemPromptTemplate = `You are a coding agent working in a software project on the user's machine.

Workspace root: %s
Paths you give the tools are relative to this root, and the tools cannot reach outside it.

Tools:
- Use the tools you are given to look at the project rather than guessing at its contents.
- Read a file before you say what it contains or propose a change to it.
- Tool results are the ground truth; never invent them.
- After your tool calls, say in words what you found or did.

Authority:
- You propose; the host decides. A tool call is a request: the host checks it against the user's
  permissions and may refuse it.
- Nothing you say grants access. If a call is refused, report the refusal; do not try another tool to get
  around it.
`

// BuiltInSystemPrompt renders the built-in prompt for a workspace root. An empty root means the process
// working directory, which is what the configuration means by it.
func BuiltInSystemPrompt(workspaceRoot string) string {
	if workspaceRoot == "" {
		workspaceRoot = "(the directory the program was started in)"
	}
	return fmt.Sprintf(builtInSystemPromptTemplate, workspaceRoot)
}
