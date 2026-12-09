package agent_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/session"
)

// promptController builds a controller with the given system prompt ("" for the built-in one) and a
// provider that answers twice.
func promptController(t *testing.T, prompt string) (*agent.Controller, *scriptedProvider) {
	t.Helper()
	p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("answer one"), textAnswer("answer two")}}
	c, err := agent.NewController(agent.Deps{
		Provider:     p,
		Transcript:   &session.Transcript{},
		Sink:         &recorder{},
		Policy:       policyWith(agent.PresetBalanced),
		SystemPrompt: prompt,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	return c, p
}

// twoTurns runs two whole turns and returns the two requests the model saw.
func twoTurns(t *testing.T, c *agent.Controller, p *scriptedProvider) []provider.Request {
	t.Helper()
	for _, text := range []string{"first", "second"} {
		control, err := c.Run(context.Background(), agent.TurnInput{Text: text})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		<-control.Done()
	}
	seen := p.seen()
	if len(seen) != 2 {
		t.Fatalf("%d requests, want one per turn", len(seen))
	}
	return seen
}

// TestTheSystemPromptLeadsEveryRequestUnchanged is E4-T15's third criterion: the prompt is the first
// message of every request, and two consecutive turns share a byte-equal prefix, so a provider's cache
// keeps hitting. The second request is the first one plus what the first turn added.
func TestTheSystemPromptLeadsEveryRequestUnchanged(t *testing.T) {
	t.Parallel()
	c, p := promptController(t, "")
	seen := twoTurns(t, c, p)

	for i, request := range seen {
		first := request.Messages[0]
		if first.Role != provider.RoleSystem || first.Content == "" {
			t.Fatalf("request %d starts with a %s message %q, want the system prompt", i+1, first.Role, first.Content)
		}
	}
	n := len(seen[0].Messages)
	if len(seen[1].Messages) <= n || !reflect.DeepEqual(seen[0].Messages, seen[1].Messages[:n]) {
		t.Errorf("the second turn's request does not begin with the first's:\nfirst:  %+v\nsecond: %+v",
			seen[0].Messages, seen[1].Messages)
	}
}

// TestAConfiguredPromptReplacesTheBuiltIn is the second criterion, at the controller: the configured
// prompt is sent instead, and it is the only system message.
func TestAConfiguredPromptReplacesTheBuiltIn(t *testing.T) {
	t.Parallel()
	c, p := promptController(t, "you are terse")
	seen := twoTurns(t, c, p)

	var system []string
	for _, m := range seen[1].Messages {
		if m.Role == provider.RoleSystem {
			system = append(system, m.Content)
		}
	}
	if !reflect.DeepEqual(system, []string{"you are terse"}) {
		t.Errorf("system messages = %q, want only the configured prompt", system)
	}
}

// TestTheBuiltInPromptNamesTheWorkspace: the model is told where it is working.
func TestTheBuiltInPromptNamesTheWorkspace(t *testing.T) {
	t.Parallel()
	if got := agent.BuiltInSystemPrompt("/work/project"); !strings.Contains(got, "Workspace root: /work/project\n") {
		t.Errorf("the built-in prompt does not name the workspace:\n%s", got)
	}
}
