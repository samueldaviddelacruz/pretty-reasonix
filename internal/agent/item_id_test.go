package agent_test

import (
	"context"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/httpclient"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
	registry "pretty-reasonix/internal/tool"
)

// TestARoundsDeltasAndCommitShareOneItemID is E4-T13's engine half: a frontend can only match a commit to the
// deltas that previewed it if both carry the same id, and can only tell two rounds apart if theirs differ.
func TestARoundsDeltasAndCommitShareOneItemID(t *testing.T) {
	t.Parallel()
	ran := 0
	tools := registry.NewRegistry()
	if err := tools.Add(counting{name: "read_file", ran: &ran, out: "file body"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	sink := &recorder{}
	c, err := agent.NewController(agent.Deps{
		Provider: &scriptedProvider{answers: [][]provider.Chunk{
			{
				provider.ReasoningChunk{Text: "thinking"},
				provider.TextChunk{Text: "first"},
				provider.ToolCallChunk{Call: provider.ToolCall{ID: "c1", Name: "read_file", Arguments: `{}`}},
				provider.DoneChunk{},
			},
			textAnswer("second"),
		}},
		Transcript: &session.Transcript{},
		Sink:       sink,
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
		Registry:   tools,
		Boundary:   registry.Boundary{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	control, err := c.Run(context.Background(), agent.TurnInput{Text: "go"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()

	var text, reasoning, commits []string
	for _, e := range sink.all() {
		switch typed := e.(type) {
		case event.TextDelta:
			text = append(text, typed.ItemID)
		case event.ReasoningDelta:
			reasoning = append(reasoning, typed.ItemID)
		case event.MessageCommitted:
			commits = append(commits, typed.ItemID)
		}
	}
	if len(text) != 2 || len(reasoning) != 1 || len(commits) != 2 {
		t.Fatalf("text %v, reasoning %v, commits %v; want 2, 1 and 2", text, reasoning, commits)
	}
	if text[0] != commits[0] || reasoning[0] != commits[0] {
		t.Errorf("round 1 has text %q, reasoning %q, commit %q", text[0], reasoning[0], commits[0])
	}
	if text[1] != commits[1] {
		t.Errorf("round 2 has text %q, commit %q", text[1], commits[1])
	}
	if commits[0] == commits[1] {
		t.Errorf("both rounds used %q", commits[0])
	}
}

// TestAReplayedRoundKeepsItsItemID: a stream that was cut and replayed is still one round. A fresh id per attempt
// would strand the first attempt's deltas in a row no commit ever corrects.
func TestAReplayedRoundKeepsItsItemID(t *testing.T) {
	t.Parallel()
	sink := &recorder{}
	p := &scriptedProvider{answers: [][]provider.Chunk{
		{
			provider.ReasoningChunk{Text: "thinking"},
			provider.TextChunk{Text: "half"},
			provider.ErrorChunk{Err: &httpclient.StreamInterruptedError{Delivered: 1}},
		},
		textAnswer("the whole answer"),
	}}
	if _, err := oneRound(roundController(t, p, sink)); err != nil {
		t.Fatalf("Round: %v", err)
	}

	seen := make(map[string]int)
	for _, e := range sink.all() {
		switch typed := e.(type) {
		case event.TextDelta:
			seen[typed.ItemID]++
		case event.ReasoningDelta:
			seen[typed.ItemID]++
		case event.MessageCommitted:
			seen[typed.ItemID]++
		}
	}
	if len(seen) != 1 {
		t.Errorf("events per item id are %v, want all four under one id", seen)
	}
}
