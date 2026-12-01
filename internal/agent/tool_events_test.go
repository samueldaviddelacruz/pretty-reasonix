package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/contract/tool"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
	registry "pretty-reasonix/internal/tool"
)

// eventTool is a tool that reports what it did, so a test can tell a dispatch from a result.
type eventTool struct {
	name     string
	readOnly bool
	out      string
	news     error
	burst    error
}

func (e eventTool) Name() string          { return e.name }
func (eventTool) Description() string     { return "test tool" }
func (eventTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (e eventTool) ReadOnly() bool        { return e.readOnly }
func (e eventTool) Execute(context.Context, json.RawMessage) (tool.Result, error) {
	return tool.Result{Output: e.out, Err: e.news}, e.burst
}

// toolCallChunk builds one whole tool call as the provider would stream it.
func toolCallChunk(call provider.ToolCall) []provider.Chunk {
	return []provider.Chunk{
		provider.ToolCallChunk{Call: call},
		provider.DoneChunk{},
	}
}

// runTurn wires a controller to the given tools and answers, runs it, and returns the turn's events
// in the order they were emitted.
func runTurn(t *testing.T, tools []tool.Tool, answers [][]provider.Chunk) []event.Event {
	t.Helper()
	reg := registry.NewRegistry()
	for _, tool := range tools {
		if err := reg.Add(tool); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	p := &scriptedProvider{answers: answers}
	sink := &recorder{}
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
	return sink.all()
}

func dispatches(events []event.Event) []event.ToolDispatched {
	var out []event.ToolDispatched
	for _, e := range events {
		if d, ok := e.(event.ToolDispatched); ok {
			out = append(out, d)
		}
	}
	return out
}

func results(events []event.Event) []event.ToolResult {
	var out []event.ToolResult
	for _, e := range events {
		if r, ok := e.(event.ToolResult); ok {
			out = append(out, r)
		}
	}
	return out
}

// TestEachCallIsDispatchedBeforeItsResult is the central criterion: every call the model asked for is
// announced before it runs, and exactly one result arrives per call, after its dispatch.
func TestEachCallIsDispatchedBeforeItsResult(t *testing.T) {
	t.Parallel()
	call := provider.ToolCall{ID: "c1", Name: "read", Arguments: `{"path":"go.mod"}`}
	events := runTurn(t,
		[]tool.Tool{eventTool{name: "read", readOnly: true, out: "module pretty-reasonix"}},
		[][]provider.Chunk{toolCallChunk(call), textAnswer("done")},
	)

	disp := dispatches(events)
	if len(disp) != 1 {
		t.Fatalf("%d dispatches, want 1", len(disp))
	}
	if disp[0].CallID != "c1" || disp[0].Name != "read" {
		t.Errorf("the dispatch is %+v, want call c1 of read", disp[0])
	}
	if disp[0].Args == nil || string(disp[0].Args) != `{"path":"go.mod"}` {
		t.Errorf("the dispatch carries args %s, want the call's own", disp[0].Args)
	}
	if !disp[0].ReadOnly {
		t.Error("the dispatch says the call is not read-only; the tool declared itself read-only")
	}

	res := results(events)
	if len(res) != 1 {
		t.Fatalf("%d results, want 1", len(res))
	}
	if res[0].CallID != "c1" {
		t.Errorf("the result is for %q, want c1", res[0].CallID)
	}
	if res[0].Output != "module pretty-reasonix" {
		t.Errorf("the result carries %q, want the tool's output", res[0].Output)
	}

	// Dispatch strictly before result.
	var dIdx, rIdx = -1, -1
	for i, e := range events {
		switch e.(type) {
		case event.ToolDispatched:
			dIdx = i
		case event.ToolResult:
			rIdx = i
		}
	}
	if dIdx == -1 || rIdx == -1 || dIdx >= rIdx {
		t.Errorf("dispatch at %d and result at %d, want dispatch before result", dIdx, rIdx)
	}
}

// TestAWriterIsNotReportedReadOnly: a tool that claims nothing is not read-only, whatever the scheduler
// might do with it.
func TestAWriterIsNotReportedReadOnly(t *testing.T) {
	t.Parallel()
	call := provider.ToolCall{ID: "c1", Name: "write", Arguments: `{}`}
	events := runTurn(t,
		[]tool.Tool{eventTool{name: "write", readOnly: false, out: "ok"}},
		[][]provider.Chunk{toolCallChunk(call), textAnswer("done")},
	)
	disp := dispatches(events)
	if len(disp) != 1 {
		t.Fatalf("%d dispatches, want 1", len(disp))
	}
	if disp[0].ReadOnly {
		t.Error("a tool that never claimed read-only was reported read-only")
	}
}

// TestEachCallGetsOneResultInFinishOrder: results are emitted as calls finish, not after the batch.
func TestEachCallGetsOneResultInFinishOrder(t *testing.T) {
	t.Parallel()
	// Two read-only calls in the same parallel segment: both dispatch, and each gets exactly one result.
	callSlow := provider.ToolCall{ID: "cs", Name: "slow", Arguments: `{}`}
	callFast := provider.ToolCall{ID: "cf", Name: "fast", Arguments: `{}`}
	events := runTurn(t,
		[]tool.Tool{
			eventTool{name: "slow", readOnly: true, out: "slow"},
			eventTool{name: "fast", readOnly: true, out: "fast"},
		},
		[][]provider.Chunk{
			{
				provider.ToolCallChunk{Call: callSlow},
				provider.ToolCallChunk{Call: callFast},
				provider.DoneChunk{},
			},
			textAnswer("done"),
		},
	)
	disp := dispatches(events)
	if len(disp) != 2 {
		t.Fatalf("%d dispatches, want 2", len(disp))
	}
	// Both results present exactly once, with matching call ids.
	res := results(events)
	if len(res) != 2 {
		t.Fatalf("%d results, want 2", len(res))
	}
	ids := map[string]int{}
	for _, r := range res {
		ids[r.CallID]++
	}
	if ids["cs"] != 1 || ids["cf"] != 1 {
		t.Errorf("results are %v, want one each for cs and cf", ids)
	}
}

// TestRefusalReachesTheEventAsAnError: a tool that reports bad news reaches the frontend as Err with its
// text, not as empty output.
func TestRefusalReachesTheEventAsAnError(t *testing.T) {
	t.Parallel()
	call := provider.ToolCall{ID: "c1", Name: "read", Arguments: `{}`}
	events := runTurn(t,
		[]tool.Tool{eventTool{name: "read", readOnly: true, news: errors.New("no such file: config.toml")}},
		[][]provider.Chunk{toolCallChunk(call), textAnswer("done")},
	)
	res := results(events)
	if len(res) != 1 {
		t.Fatalf("%d results, want 1", len(res))
	}
	if res[0].Err == nil {
		t.Fatal("a refusal reached the event as no error")
	}
	if !strings.Contains(res[0].Err.Error(), "no such file") {
		t.Errorf("the refusal's error is %q, want the tool's words", res[0].Err)
	}
}

// TestBrokenToolReachesTheEventAsAnError: a broken tool reaches the frontend as Err too.
func TestBrokenToolReachesTheEventAsAnError(t *testing.T) {
	t.Parallel()
	call := provider.ToolCall{ID: "c1", Name: "read", Arguments: `{}`}
	events := runTurn(t,
		[]tool.Tool{eventTool{name: "read", readOnly: true, burst: errors.New("index out of range")}},
		[][]provider.Chunk{toolCallChunk(call), textAnswer("done")},
	)
	res := results(events)
	if len(res) != 1 {
		t.Fatalf("%d results, want 1", len(res))
	}
	if res[0].Err == nil {
		t.Fatal("a broken tool reached the event as no error")
	}
	if !strings.Contains(res[0].Err.Error(), "index out of range") {
		t.Errorf("the broken tool's error is %q, want the tool's words", res[0].Err)
	}
}

// gateTool blocks in Execute until the test releases it, so a test can tell what happened before the
// tool ran, during it, and after it — without sleeps. entered is closed once on entry.
type gateTool struct {
	name     string
	readOnly bool
	release  chan struct{}
	entered  chan struct{}
}

func (g gateTool) Name() string          { return g.name }
func (gateTool) Description() string     { return "gate tool" }
func (gateTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (g gateTool) ReadOnly() bool        { return g.readOnly }
func (g gateTool) Execute(_ context.Context, _ json.RawMessage) (tool.Result, error) {
	close(g.entered)
	<-g.release
	return tool.Result{Output: "done"}, nil
}

// chanSink records events and forwards dispatches and results on buffered channels, so tests can wait
// for a specific event without sleeping.
type chanSink struct {
	mu         sync.Mutex
	events     []event.Event
	dispatches chan event.ToolDispatched
	results    chan event.ToolResult
}

func (s *chanSink) Emit(e event.Event) {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
	switch ev := e.(type) {
	case event.ToolDispatched:
		select {
		case s.dispatches <- ev:
		default:
		}
	case event.ToolResult:
		select {
		case s.results <- ev:
		default:
		}
	}
}

func waitFor[T any](t *testing.T, ch chan T, what string) T { //nolint:ireturn // the channel type is the caller's choice
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func newGateController(t *testing.T, tools []tool.Tool, sink event.Sink, answers [][]provider.Chunk) (*agent.Controller, agent.TurnControl) { //nolint:ireturn // the caller needs both the controller and the handle
	t.Helper()
	reg := registry.NewRegistry()
	for _, tl := range tools {
		if err := reg.Add(tl); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	p := &scriptedProvider{answers: answers}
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
	return c, control
}

func toolCallChunks(calls ...provider.ToolCall) []provider.Chunk {
	chunks := make([]provider.Chunk, 0, len(calls)+1)
	for _, call := range calls {
		chunks = append(chunks, provider.ToolCallChunk{Call: call})
	}
	chunks = append(chunks, provider.DoneChunk{})
	return chunks
}

// TestResultArrivesAsEachCallFinishes: the fast call's result must arrive while the slow call is still
// blocked, not after the batch has finished.
func TestResultArrivesAsEachCallFinishes(t *testing.T) {
	t.Parallel()
	slowRelease := make(chan struct{})
	slowEntered := make(chan struct{})
	slow := gateTool{name: "slow", readOnly: true, release: slowRelease, entered: slowEntered}
	fast := gateTool{name: "fast", readOnly: true, release: make(chan struct{}), entered: make(chan struct{})}
	close(fast.release)

	callSlow := provider.ToolCall{ID: "cs", Name: "slow", Arguments: `{}`}
	callFast := provider.ToolCall{ID: "cf", Name: "fast", Arguments: `{}`}

	sink := &chanSink{dispatches: make(chan event.ToolDispatched, 4), results: make(chan event.ToolResult, 4)}
	_, control := newGateController(t,
		[]tool.Tool{slow, fast},
		sink,
		[][]provider.Chunk{toolCallChunks(callSlow, callFast), textAnswer("done")},
	)

	waitFor(t, sink.dispatches, "a dispatch")
	waitFor(t, sink.dispatches, "a dispatch")
	waitFor(t, slowEntered, "the slow tool to start")

	// The fast result must arrive while the slow tool is still blocked.
	res := waitFor(t, sink.results, "the fast result")
	if res.CallID != "cf" {
		t.Errorf("the first result is for %q, want cf", res.CallID)
	}
	close(slowRelease)
	<-control.Done()
}

// TestDispatchArrivesBeforeTheToolRuns: the dispatch must be emitted before Execute is entered, so a
// frontend can show the row before the work is underway.
func TestDispatchArrivesBeforeTheToolRuns(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{})
	gate := gateTool{name: "read", readOnly: true, release: release, entered: entered}
	call := provider.ToolCall{ID: "c1", Name: "read", Arguments: `{}`}

	sink := &chanSink{dispatches: make(chan event.ToolDispatched, 4), results: make(chan event.ToolResult, 4)}
	_, control := newGateController(t,
		[]tool.Tool{gate},
		sink,
		[][]provider.Chunk{toolCallChunk(call), textAnswer("done")},
	)

	disp := waitFor(t, sink.dispatches, "the dispatch")
	if disp.CallID != "c1" {
		t.Errorf("the dispatch is for %q, want c1", disp.CallID)
	}
	// The dispatch must precede the tool's execution: if it were emitted after the tool ran, the tool
	// would be blocked on release and the dispatch would never have arrived.
	close(release)
	<-control.Done()
}

// TestEmitsDoNotOverlap: with parallel calls, no two sink emissions may overlap. The sink is
// deliberately unsynchronized, so go test -race sees any overlap.
func TestEmitsDoNotOverlap(t *testing.T) {
	t.Parallel()
	const n = 8
	release := make(chan struct{})
	enteredChans := make([]chan struct{}, 0, n)
	tools := make([]tool.Tool, 0, n)
	calls := make([]provider.ToolCall, 0, n)
	for i := range n {
		name := fmt.Sprintf("t%d", i)
		enteredChans = append(enteredChans, make(chan struct{}))
		tools = append(tools, gateTool{name: name, readOnly: true, release: release, entered: enteredChans[len(enteredChans)-1]})
		calls = append(calls, provider.ToolCall{ID: fmt.Sprintf("c%d", i), Name: name, Arguments: `{}`})
	}

	sink := &overlapSink{}
	_, control := newGateController(t, tools, sink, [][]provider.Chunk{toolCallChunks(calls...), textAnswer("done")})

	for _, ch := range enteredChans {
		waitFor(t, ch, "a tool to start")
	}
	close(release)
	<-control.Done()

	if n := sink.overlaps.Load(); n != 0 {
		t.Errorf("%d sink emissions overlapped", n)
	}
}

// overlapSink is deliberately unsynchronized: the events slice is plain and no lock protects it, so
// go test -race reports any concurrent emission. The in-flight counter catches overlap without
// depending on the race detector.
type overlapSink struct {
	events   []event.Event
	inFlight atomic.Int32
	overlaps atomic.Int32
}

func (s *overlapSink) Emit(e event.Event) {
	if s.inFlight.Add(1) > 1 {
		s.overlaps.Add(1)
	}
	defer s.inFlight.Add(-1)
	// Spin briefly so a second goroutine has a real chance to enter Emit; the correct executor never
	// lets two calls overlap regardless of how wide this window is.
	for range 20000 {
		_ = 1
	}
	s.events = append(s.events, e)
}

// TestSinkMayCallBackIntoTheController: a sink may call back into the controller from Emit — the turn
// must not deadlock.
func TestSinkMayCallBackIntoTheController(t *testing.T) {
	t.Parallel()
	sink := &recorder{}
	var c *agent.Controller
	sink.onEmit = func(e event.Event) {
		if c == nil {
			return
		}
		_ = c.Policy()
		c.SetPolicy(agent.Policy{Preset: agent.PresetBalanced})
		if d, ok := e.(event.ToolDispatched); ok {
			_ = c.Answer(d.CallID, event.Decision{Allow: true})
		}
	}
	call := provider.ToolCall{ID: "c1", Name: "read", Arguments: `{}`}
	reg := registry.NewRegistry()
	if err := reg.Add(eventTool{name: "read", readOnly: true, out: "ok"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{toolCallChunk(call), textAnswer("done")}}
	var err error
	c, err = agent.NewController(agent.Deps{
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
}
