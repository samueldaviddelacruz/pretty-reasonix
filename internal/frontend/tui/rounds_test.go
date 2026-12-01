package tui_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/contract/tool"
	"pretty-reasonix/internal/frontend/tui"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
	registry "pretty-reasonix/internal/tool"
)

// scriptedProvider answers with a queue of streams, one per request.
type scriptedProvider struct {
	mu      sync.Mutex
	answers [][]provider.Chunk
}

func (*scriptedProvider) Name() string { return "scripted" }

func (s *scriptedProvider) Stream(_ context.Context, _ provider.Request) (<-chan provider.Chunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	answer := s.answers[0]
	s.answers = s.answers[1:]
	chunks := make(chan provider.Chunk, len(answer))
	for _, chunk := range answer {
		chunks <- chunk
	}
	close(chunks)
	return chunks, nil
}

// countingTool is the one tool the turn calls; it reports its runs so the test can prove the loop went around.
type countingTool struct {
	ran *int
}

func (countingTool) Name() string        { return "read_file" }
func (countingTool) Description() string { return "counts its runs" }
func (countingTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object"}`)
}
func (countingTool) ReadOnly() bool { return true }
func (c countingTool) Execute(context.Context, json.RawMessage) (tool.Result, error) {
	*c.ran++
	return tool.Result{Output: "module pretty-reasonix"}, nil
}

// sink collects the events the controller emits.
type sink struct {
	mu     sync.Mutex
	events []event.Event
}

func (s *sink) Emit(e event.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

// TestATwoRoundTurnKeepsItsRowsInOrder is E4-T13's criterion: a turn with a tool call between two texts must keep its
// two answers as two rows, in order, instead of letting round 2's deltas append onto round 1's row.
func TestATwoRoundTurnKeepsItsRowsInOrder(t *testing.T) {
	t.Parallel()
	ran := 0
	reg := registry.NewRegistry()
	if err := reg.Add(countingTool{ran: &ran}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{
		{
			provider.TextChunk{Text: "first "},
			provider.TextChunk{Text: "text"},
			provider.ToolCallChunk{Call: provider.ToolCall{ID: "c1", Name: "read_file", Arguments: `{"path":"go.mod"}`}},
			provider.DoneChunk{},
		},
		{
			provider.TextChunk{Text: "second "},
			provider.TextChunk{Text: "text"},
			provider.DoneChunk{},
		},
	}}
	sink := &sink{}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: &session.Transcript{},
		Sink:       sink,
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

	if ran != 1 {
		t.Fatalf("the tool ran %d times, want once", ran)
	}

	r := tui.NewReducer()
	sink.mu.Lock()
	for _, e := range sink.events {
		r.Apply(e)
	}
	sink.mu.Unlock()

	var rows []tui.Row
	for _, row := range r.Rows() {
		if row.Kind == tui.RowUser || row.Kind == tui.RowSay || row.Kind == tui.RowTool {
			rows = append(rows, row)
		}
	}
	if len(rows) != 4 {
		t.Fatalf("%d rows, want user, say, tool, say: %+v", len(rows), rows)
	}
	if rows[0].Kind != tui.RowUser || rows[1].Kind != tui.RowSay || rows[2].Kind != tui.RowTool || rows[3].Kind != tui.RowSay {
		t.Fatalf("row kinds are %v, %v, %v, %v; want user, say, tool, say", rows[0].Kind, rows[1].Kind, rows[2].Kind, rows[3].Kind)
	}
	if rows[1].Text != "first text" {
		t.Errorf("round 1 answer is %q, want %q", rows[1].Text, "first text")
	}
	if rows[3].Text != "second text" {
		t.Errorf("round 2 answer is %q, want %q", rows[3].Text, "second text")
	}
}
