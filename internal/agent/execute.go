package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/contract/tool"
	"pretty-reasonix/internal/session"
	sessiontool "pretty-reasonix/internal/tool"
)

var (
	// ErrNoRegistry reports a batch with nowhere to look tools up.
	ErrNoRegistry = errors.New("a batch needs a tool registry")
	// ErrNoContext reports a batch with no context, which is a wiring mistake rather than a cancelled turn.
	ErrNoContext = errors.New("a batch needs a context")
	// ErrUnknownTool reports a call naming a tool nobody registered.
	ErrUnknownTool = errors.New("no such tool")
)

// Executor runs a planned batch of tool calls.
type Executor struct {
	// Registry is where a call's tool is looked up.
	Registry *sessiontool.Registry
	// Boundary bounds every result on entry, once (E5-T3).
	Boundary sessiontool.Boundary
	// Concurrency caps how many calls one parallel segment may start at once. Zero means MaxParallel.
	//
	// It exists separately from MaxParallel because the planner already chunks a run to that size, and a
	// caller may want a lower ceiling (a test, or a machine doing something else) without changing the plan.
	Concurrency int
	// Sink is where dispatch and result events go. A nil sink is allowed: an executor with no sink runs
	// the same way, it just reports nothing.
	Sink event.Sink
	// TurnID is the turn the events belong to. Events carry it so a frontend can tell one turn's rows
	// from the next turn's without trusting the order it was told.
	TurnID string
}

// ToolOutcome is what one call produced.
type ToolOutcome struct {
	// Call is the call this is about, so a result can be matched to what asked for it.
	Call provider.ToolCall
	// Result is the bounded output.
	Result sessiontool.Bound
	// News is what the tool reported about the world — a missing file, a non-zero exit. It is kept apart
	// from Broken because the turn continues, and it is kept at all because dropping it left the model
	// with an empty result and nothing to say.
	News error
	// Broken is the tool failing as software — a panic guard, a bug. A tool reporting bad news puts it in
	// Result via Result.Err instead, and the turn continues. The two are kept apart so a broken tool never
	// reads as a missing file.
	Broken error
}

// Outcome is what a batch produced.
type Outcome struct {
	// Results are in call order, whatever order they finished in — the transcript reads as a conversation,
	// not as a race.
	Results []ToolOutcome
	// Cut reports that a decision barrier stopped the plan.
	Cut bool
	// Deferred are the calls a barrier held back.
	Deferred []provider.ToolCall
	// Interrupted reports that the turn was cancelled partway, so Results holds what finished and nothing
	// else.
	Interrupted bool
}

// Run executes a plan's segments in order.
//
// Results are written by index into a slice sized before the goroutines start, never appended from them: an
// append from two goroutines is a data race that passes a single-threaded test and corrupts a transcript
// under load (rule [#69]). The plan is what decides which calls may run together; this type only obeys it.
func (e Executor) Run(ctx context.Context, plan Plan) Outcome {
	outcome := Outcome{Cut: plan.Cut, Deferred: plan.Deferred}
	if e.Registry == nil {
		outcome.Results = []ToolOutcome{{Broken: ErrNoRegistry}}
		return outcome
	}
	// Refused rather than defaulted: substituting Background would make every call unbounded and nothing
	// would ever report why.
	if ctx == nil {
		outcome.Results = []ToolOutcome{{Broken: ErrNoContext}}
		return outcome
	}
	limit := e.Concurrency
	if limit <= 0 || limit > MaxParallel {
		limit = MaxParallel
	}

	// One lock for the batch rather than one per segment, so no two calls of it can report at once.
	var emitMu sync.Mutex
	var done []ToolOutcome
	for _, segment := range plan.Segments {
		// Checked before each segment rather than inside it: a cancelled turn should not start work it will
		// have to abandon, and what it already has is kept.
		if ctx.Err() != nil {
			outcome.Interrupted = true
			break
		}
		if !segment.Parallel || len(segment.Calls) == 1 {
			done = append(done, e.runSerially(ctx, segment.Calls, &emitMu)...)
		} else {
			done = append(done, e.runTogether(ctx, segment.Calls, limit, &emitMu)...)
		}
		if ctx.Err() != nil {
			outcome.Interrupted = true
			break
		}
	}
	outcome.Results = done
	return outcome
}

// runSerially runs calls one at a time, in order.
func (e Executor) runSerially(ctx context.Context, calls []provider.ToolCall, emitMu *sync.Mutex) []ToolOutcome {
	results := make([]ToolOutcome, 0, len(calls))
	for _, call := range calls {
		if ctx.Err() != nil {
			break
		}
		results = append(results, e.runOne(ctx, call, emitMu))
	}
	return results
}

// runTogether runs a parallel segment with a cap, writing each result where it belongs.
func (e Executor) runTogether(ctx context.Context, calls []provider.ToolCall, limit int, emitMu *sync.Mutex) []ToolOutcome {
	// Sized before anything starts, and written by index: no goroutine appends.
	results := make([]ToolOutcome, len(calls))
	slots := make(chan struct{}, limit)
	var wg sync.WaitGroup

	for index, call := range calls {
		if ctx.Err() != nil {
			results[index] = ToolOutcome{Call: call}
			continue
		}
		wg.Add(1)
		go func(index int, call provider.ToolCall) {
			defer wg.Done()
			// The slot is taken inside the goroutine so acquiring it cannot block the loop that starts them.
			slots <- struct{}{}
			defer func() { <-slots }()
			results[index] = e.runOne(ctx, call, emitMu)
		}(index, call)
	}
	wg.Wait()
	return results
}

// runOne announces a call, runs it and reports it.
//
// Here and nowhere else, so every path through execute is announced once and reported once.
func (e Executor) runOne(ctx context.Context, call provider.ToolCall, emitMu *sync.Mutex) ToolOutcome {
	e.emitDispatch(call, emitMu)
	outcome := e.execute(ctx, call)
	e.emitResult(outcome, emitMu)
	return outcome
}

// execute looks a call's tool up, runs it, and bounds the result.
//
// One path for both failure kinds. A tool that returns bad news has it in Result.Err and the outcome records a
// result; a tool that breaks has it in Broken. Both end up in the same slice, bounded the same way, so the
// transcript cannot grow two shapes for "the tool did not do what was asked".
func (e Executor) execute(ctx context.Context, call provider.ToolCall) ToolOutcome {
	outcome := ToolOutcome{Call: call}
	found, known := e.Registry.Lookup(call.Name)
	if !known {
		outcome.Broken = fmt.Errorf("%w: %q", ErrUnknownTool, call.Name)
		return outcome
	}

	result, err := found.Execute(ctx, json.RawMessage(call.Arguments))
	// A tool that succeeded keeps its result, even if the turn was cancelled in the microseconds since. The
	// work is done; throwing it away would violate the one thing cancellation is supposed to guarantee, and
	// the old check here did exactly that whenever the cancel landed between Execute returning and this line.
	outcome.News = result.Err
	if err != nil {
		if ctx.Err() != nil {
			// Cancelled while it ran, so the failure is the interruption rather than anything the tool did.
			outcome.Broken = ctx.Err()
			return outcome
		}
		outcome.Broken = fmt.Errorf("%s: %w", call.Name, err)
		return outcome
	}
	bounded, boundErr := e.Boundary.Bound(result)
	if boundErr != nil {
		outcome.Broken = fmt.Errorf("%s: %w", call.Name, boundErr)
		return outcome
	}
	outcome.Result = bounded
	return outcome
}

// emitDispatch says the call is about to start. It is emitted before the tool runs so a frontend can
// show the row before the work is underway, and it carries the tool's own claim of being read-only: a
// tool that says nothing is reported as not read-only, because "not claimed" is not "claimed falsely".
func (e Executor) emitDispatch(call provider.ToolCall, emitMu *sync.Mutex) {
	if e.Sink == nil {
		return
	}
	readOnly := false
	if found, known := e.Registry.Lookup(call.Name); known {
		if ro, ok := found.(tool.ReadOnly); ok {
			readOnly = ro.ReadOnly()
		}
	}
	// Serialized across the whole batch, because a sink is promised one Emit at a time and parallel calls finish
	// on their own goroutines. The lock is the batch's own: under the controller's, a sink that calls back into the
	// controller would deadlock.
	emitMu.Lock()
	defer emitMu.Unlock()
	e.Sink.Emit(event.ToolDispatched{
		TurnID:   e.TurnID,
		CallID:   call.ID,
		Name:     call.Name,
		Args:     json.RawMessage(call.Arguments),
		ReadOnly: readOnly,
	})
}

// emitResult says the call finished. It carries the same refusal the transcript message does: a tool
// reporting bad news reaches the frontend as an error with its words, and a broken tool reaches it as
// an error too. A clean result reaches it as output and nothing else.
func (e Executor) emitResult(outcome ToolOutcome, emitMu *sync.Mutex) {
	if e.Sink == nil {
		return
	}
	// Broken first, as in Messages: what the person sees and what the model reads name the same failure.
	err := outcome.Broken
	if err == nil {
		err = outcome.News
	}
	emitMu.Lock()
	defer emitMu.Unlock()
	e.Sink.Emit(event.ToolResult{
		CallID:    outcome.Call.ID,
		Output:    outcome.Result.Visible,
		Truncated: outcome.Result.Truncated,
		Err:       err,
	})
}

// Messages turns an outcome into the transcript entries the model reads.
//
// One path, so the two failure kinds cannot drift into two shapes: a broken tool says so in the text the model
// sees rather than ending the turn, because a model that is told "that tool is broken" can choose another and a
// turn that ended cannot.
func (o Outcome) Messages(turnID string, roundNum int) []session.Message {
	messages := make([]session.Message, 0, len(o.Results))
	for index, result := range o.Results {
		content := result.Result.Visible
		switch {
		case result.Broken != nil:
			content = "the tool could not run: " + result.Broken.Error()
		case result.News != nil:
			// The tool reached the world and the world said no. That is a result, not a failure, and the
			// model needs the words to act on it.
			content = result.News.Error()
		case result.Result.Truncated:
			content += "\n(output truncated)"
		}
		messages = append(messages, session.Message{
			ID:         fmt.Sprintf("%s/r%d/tool-%02d", turnID, roundNum, index),
			Role:       provider.RoleTool,
			Content:    content,
			RawContent: content,
			Hidden:     false,
			ToolCallID: result.Call.ID,
		})
	}
	return messages
}
