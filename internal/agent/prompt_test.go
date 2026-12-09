package agent_test

import (
	"context"
	"reflect"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
)

// recordingController builds a controller whose transcript starts with one user message and returns
// the provider so requests can be asserted on.
func recordingController(t *testing.T, prompt string) (*agent.Controller, *scriptedProvider) {
	t.Helper()
	p := &scriptedProvider{answers: [][]provider.Chunk{
		textAnswer("answer one"),
		textAnswer("answer two"),
	}}
	transcript := &session.Transcript{}
	transcript.Append(session.Message{ID: "u1", Role: provider.RoleUser, Content: "hello"})
	c, err := agent.NewController(agent.Deps{
		Provider:     p,
		Transcript:   transcript,
		Sink:         &recorder{},
		Policy:       agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}, Preset: agent.PresetBalanced, Sandbox: config.Sandbox{}},
		SystemPrompt: prompt,
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	return c, p
}

func TestBuiltInPromptIsTheFirstMessageOfEveryRequest(t *testing.T) {
	t.Parallel()
	c, p := recordingController(t, "")

	if _, err := c.Round(context.Background(), "turn-1", c.Policy(), 1); err != nil {
		t.Fatalf("Round: %v", err)
	}

	seen := p.seen()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	if seen[0].Messages[0].Role != provider.RoleSystem {
		t.Errorf("first message role is %q, want system", seen[0].Messages[0].Role)
	}
	if seen[0].Messages[0].Content == "" {
		t.Error("the system prompt is empty")
	}
}

func TestSystemPromptReplacesTheBuiltInPrompt(t *testing.T) {
	t.Parallel()
	c, p := recordingController(t, "you are terse")

	if _, err := c.Round(context.Background(), "turn-1", c.Policy(), 1); err != nil {
		t.Fatalf("Round: %v", err)
	}

	seen := p.seen()
	if seen[0].Messages[0].Role != provider.RoleSystem {
		t.Fatalf("first message role is %q, want system", seen[0].Messages[0].Role)
	}
	if seen[0].Messages[0].Content != "you are terse" {
		t.Errorf("first message is %q, want the configured prompt", seen[0].Messages[0].Content)
	}
}

func TestTwoConsecutiveRequestsShareAByteEqualPrefix(t *testing.T) {
	t.Parallel()
	c, p := recordingController(t, "")

	// Two rounds: the transcript grows between them, so the prefix is the only part that can match.
	if _, err := c.Round(context.Background(), "turn-1", c.Policy(), 1); err != nil {
		t.Fatalf("Round 1: %v", err)
	}
	if _, err := c.Round(context.Background(), "turn-1", c.Policy(), 2); err != nil {
		t.Fatalf("Round 2: %v", err)
	}

	seen := p.seen()
	if len(seen) != 2 {
		t.Fatalf("%d requests, want 2", len(seen))
	}
	if seen[0].Messages[0].Content != seen[1].Messages[0].Content {
		t.Errorf("system prompt differs across turns: %q vs %q", seen[0].Messages[0].Content, seen[1].Messages[0].Content)
	}
	n := len(seen[0].Messages)
	if len(seen[1].Messages) < n {
		t.Fatalf("second request has %d messages, want at least the first's %d", len(seen[1].Messages), n)
	}
	if !reflect.DeepEqual(seen[0].Messages, seen[1].Messages[:n]) {
		t.Errorf("prefix differs:\nfirst:  %+v\nsecond: %+v", seen[0].Messages, seen[1].Messages[:n])
	}
}
