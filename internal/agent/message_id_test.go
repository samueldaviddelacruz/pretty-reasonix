package agent_test

import (
	"context"
	"strings"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
	registry "pretty-reasonix/internal/tool"
)

// TestAssistantAndToolIDsCarryTheRound is R1: two rounds of one turn must not share an id, and a tool id must
// be unique within its round too.
func TestAssistantAndToolIDsCarryTheRound(t *testing.T) {
	t.Parallel()
	ran := 0
	reg := registry.NewRegistry()
	if err := reg.Add(counting{name: "read_file", ran: &ran, out: "file body"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{
		{
			provider.ToolCallChunk{Call: provider.ToolCall{ID: "c1", Name: "read_file", Arguments: `{}`}},
			provider.DoneChunk{},
		},
		textAnswer("the answer"),
	}}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: &session.Transcript{},
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
		Registry:   reg,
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

	ids := map[string]bool{}
	var sawR1Tool, sawR2Assistant bool
	for _, m := range c.Messages() {
		if ids[m.ID] {
			t.Errorf("duplicate id %q", m.ID)
		}
		ids[m.ID] = true
		if strings.Contains(m.ID, "/r1/tool-") {
			sawR1Tool = true
		}
		if strings.Contains(m.ID, "/r2/assistant") {
			sawR2Assistant = true
		}
	}
	if !sawR1Tool {
		t.Error("no tool message carries /r1/ in its id")
	}
	if !sawR2Assistant {
		t.Error("no assistant message carries /r2/ in its id")
	}
}

// TestAResumedSessionStartsAfterTheHighestTurnInItsLog is R3: a resumed session continues at the next turn
// number rather than restarting at one, which is what would repeat ids already in the log.
func TestAResumedSessionStartsAfterTheHighestTurnInItsLog(t *testing.T) {
	t.Parallel()
	layout := session.NewLayout(t.TempDir(), "sess-resume")
	transcript, err := session.NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first"), textAnswer("second")}}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: transcript,
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	for _, input := range []string{"one", "two"} {
		control, runErr := c.Run(context.Background(), agent.TurnInput{Text: input})
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
		<-control.Done()
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}

	resumed, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}
	p2 := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("third")}}
	c2, err := agent.NewController(agent.Deps{
		Provider:   p2,
		Transcript: resumed,
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	control, err := c2.Run(context.Background(), agent.TurnInput{Text: "three"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()

	var inputIDs []string
	for _, m := range c2.Messages() {
		if strings.HasSuffix(m.ID, "/input") {
			inputIDs = append(inputIDs, m.ID)
		}
	}
	if len(inputIDs) != 3 || inputIDs[2] != "turn-0003/input" {
		t.Errorf("input ids are %v, want turn-0001, turn-0002, turn-0003", inputIDs)
	}
}

// TestANewSessionStartsAtTurnOne is R3's other half: a session with nothing in its log starts at one.
func TestANewSessionStartsAtTurnOne(t *testing.T) {
	t.Parallel()
	p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("hello")}}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: &session.Transcript{},
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	control, err := c.Run(context.Background(), agent.TurnInput{Text: "go"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()
	for _, m := range c.Messages() {
		if strings.HasSuffix(m.ID, "/input") && m.ID != "turn-0001/input" {
			t.Errorf("the first turn's input id is %q, want turn-0001/input", m.ID)
		}
	}
}

// TestTurnIDsBelongToTheController is R4: two controllers over the same process must not share a counter, so
// the second one starts at one again.
func TestTurnIDsBelongToTheController(t *testing.T) {
	t.Parallel()
	mk := func() *agent.Controller {
		p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("a"), textAnswer("b")}}
		c, err := agent.NewController(agent.Deps{
			Provider:   p,
			Transcript: &session.Transcript{},
			Sink:       &recorder{},
			Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
		})
		if err != nil {
			t.Fatalf("NewController: %v", err)
		}
		return c
	}
	c1 := mk()
	control, err := c1.Run(context.Background(), agent.TurnInput{Text: "one"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()

	c2 := mk()
	control, err = c2.Run(context.Background(), agent.TurnInput{Text: "two"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()

	var c2Input string
	for _, m := range c2.Messages() {
		if strings.HasSuffix(m.ID, "/input") {
			c2Input = m.ID
		}
	}
	if c2Input != "turn-0001/input" {
		t.Errorf("the second controller's first turn used %q, want turn-0001/input", c2Input)
	}
}

// TestAResumedSessionNeverRepeatsAMessageID is the named criterion: write a session with two turns to disk,
// resume it, run a two-round turn, and read the log back — every id must be distinct.
func TestAResumedSessionNeverRepeatsAMessageID(t *testing.T) {
	t.Parallel()
	layout := session.NewLayout(t.TempDir(), "sess-distinct")
	transcript, err := session.NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first"), textAnswer("second")}}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: transcript,
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	for _, input := range []string{"one", "two"} {
		control, runErr := c.Run(context.Background(), agent.TurnInput{Text: input})
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
		<-control.Done()
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}

	resumed, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}

	ran := 0
	reg := registry.NewRegistry()
	if addErr := reg.Add(counting{name: "read_file", ran: &ran, out: "file body"}); addErr != nil {
		t.Fatalf("Add: %v", addErr)
	}
	p2 := &scriptedProvider{answers: [][]provider.Chunk{
		{
			provider.ToolCallChunk{Call: provider.ToolCall{ID: "c1", Name: "read_file", Arguments: `{}`}},
			provider.DoneChunk{},
		},
		textAnswer("the answer"),
	}}
	c2, err := agent.NewController(agent.Deps{
		Provider:   p2,
		Transcript: resumed,
		Sink:       &recorder{},
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
		Registry:   reg,
		Boundary:   registry.Boundary{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	control, err := c2.Run(context.Background(), agent.TurnInput{Text: "three"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	<-control.Done()
	if closeErr := resumed.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}

	messages, err := session.ReadTranscript(layout.Events, layout.Canonical)
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}
	seen := make(map[string]bool)
	for _, m := range messages {
		if seen[m.ID] {
			t.Errorf("duplicate id %q", m.ID)
		}
		seen[m.ID] = true
	}
}

// TestTheNextTurnFollowsTheHighestNumberInTheLog: the seed is the highest number, not the last one written, not a count,
// and not the greatest string, which puts turn-9999 after turn-10000. Ids no turn wrote are ignored.
func TestTheNextTurnFollowsTheHighestNumberInTheLog(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ids  []string
		want string
	}{
		"not the last":            {[]string{"turn-0007/input", "turn-0003/input"}, "turn-0008/input"},
		"not a count":             {[]string{"turn-0041/assistant"}, "turn-0042/input"},
		"a number, not a string":  {[]string{"turn-10000/input", "turn-9999/input"}, "turn-10001/input"},
		"ids no turn wrote":       {[]string{"", "u1", "turn-abc/input", "note/turn-0900", "turn-0002/r1/tool-09"}, "turn-0003/input"},
		"a session with no turns": {nil, "turn-0001/input"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			transcript := &session.Transcript{}
			for _, id := range tc.ids {
				transcript.Append(session.Message{ID: id, Role: provider.RoleUser, Content: "earlier"})
			}
			c, err := agent.NewController(agent.Deps{
				Provider:   &scriptedProvider{answers: [][]provider.Chunk{textAnswer("answer")}},
				Transcript: transcript,
				Sink:       &recorder{},
				Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
			})
			if err != nil {
				t.Fatalf("NewController: %v", err)
			}
			control, err := c.Run(context.Background(), agent.TurnInput{Text: "go"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			<-control.Done()
			var got string
			for _, m := range c.Messages()[len(tc.ids):] {
				if strings.HasSuffix(m.ID, "/input") {
					got = m.ID
					break
				}
			}
			if got != tc.want {
				t.Errorf("the turn began with %q, want %q", got, tc.want)
			}
		})
	}
}
