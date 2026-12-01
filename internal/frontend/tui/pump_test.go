// White-box: the pump and its message are unexported, and the batching rule is the subject.
//
//nolint:testpackage // the subject is unexported
package tui

import (
	"bytes"
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"pretty-reasonix/internal/contract/event"
)

// collectInto runs a pump against a sink and returns a channel of what it sent.
//
// No sleeps: the pump is given a sink, the test queues events, and then it waits on the destination until the batch it
// expects arrives. A test that waited for a duration would be guessing at scheduling it cannot see.
func collectInto(t *testing.T, sink *event.ChannelSink) (<-chan batchMsg, context.CancelFunc) {
	t.Helper()
	batches := make(chan batchMsg, 8)
	ctx, stop := context.WithCancel(context.Background())
	go newPump(sink, func(msg tea.Msg) {
		if batch, ok := msg.(batchMsg); ok {
			batches <- batch
		}
	}).run(ctx)
	return batches, stop
}

// next waits for one batch or fails, which is the only place a timeout is legitimate: the subject is "does it arrive".
func next(t *testing.T, batches <-chan batchMsg) batchMsg {
	t.Helper()
	select {
	case batch := <-batches:
		return batch
	case <-time.After(5 * time.Second):
		t.Fatal("no batch arrived; this timeout is the subject, not a sleep")
		return batchMsg{}
	}
}

// TestABurstCostsOneRender is the criterion's first clause. Three events queued before the pump reads are one message,
// because a render is the expensive thing and fifty deltas should not buy fifty of them.
func TestABurstCostsOneRender(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	// Queued *before* the pump starts, or the assertion races it: a pump already reading can take the first event on its
	// own, and the "burst" is then two. This test failed intermittently for exactly that reason.
	sink.Emit(event.TurnStarted{TurnID: "t1"})
	sink.Emit(event.TextDelta{TurnID: "t1", ItemID: "i", Text: "a"})
	sink.Emit(event.TextDelta{TurnID: "t1", ItemID: "i", Text: "b"})

	batches, stop := collectInto(t, sink)
	defer stop()

	batch := next(t, batches)
	if len(batch.Events) != 3 {
		t.Fatalf("the first batch holds %d events, want all 3 queued", len(batch.Events))
	}
}

// TestALossIsCountedAndCarried is the criterion's third clause: dropping is surfaced rather than silent.
func TestALossIsCountedAndCarried(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()

	// Filled before the pump starts, so the overflow is deterministic rather than a race with the reader.
	for range event.SinkBufferSize + 5 {
		sink.Emit(event.TextDelta{TurnID: "t1", ItemID: "i", Text: "x"})
	}
	if sink.Dropped() != 5 {
		t.Fatalf("the sink dropped %d events, want 5 over the buffer", sink.Dropped())
	}

	batches, stop := collectInto(t, sink)
	defer stop()
	batch := next(t, batches)
	if batch.Lost < 5 {
		t.Errorf("the batch reports %d lost, want at least the 5 the sink counted", batch.Lost)
	}
	if len(batch.Events) == 0 {
		t.Error("a batch that reports a loss should also carry what survived it")
	}
}

// TestATurnThatEndsBehindAFullBufferStopsTheSpinner is E10-T12 seen from the program: the burst that overflows the sink
// is followed by the end of the turn, and a model fed what the pump sends must come out idle.
func TestATurnThatEndsBehindAFullBufferStopsTheSpinner(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	sink.Emit(event.TurnStarted{TurnID: "t1", Input: "q"})
	for range event.SinkBufferSize * 2 {
		sink.Emit(event.TextDelta{TurnID: "t1", ItemID: "i", Text: "x"})
	}
	sink.Emit(event.TurnDone{TurnID: "t1", Status: event.StatusDone})

	batches, stop := collectInto(t, sink)
	defer stop()

	clock := &fakeClock{now: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)}
	state := newModel(Options{Now: clock.Now})
	state.Update(next(t, batches))
	if state.animating {
		t.Error("the turn ended behind a full buffer and the program still believes it is running")
	}
}

// TestThePumpNeverSendsAnEmptyBatch: a wake-up whose events an earlier drain already took is not a reason to render.
func TestThePumpNeverSendsAnEmptyBatch(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	// A wake-up is pending, and what it announced is gone.
	sink.Emit(event.TurnStarted{TurnID: "t1"})
	sink.Drain()

	batches, stop := collectInto(t, sink)
	defer stop()
	// The pump takes the stale wake-up before the next event exists. Without this wait the event can arrive first, and
	// the stale wake-up is then about something.
	for deadline := time.Now().Add(5 * time.Second); len(sink.Ready()) != 0; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("the pump never took the wake-up; this timeout is the subject")
		}
	}
	sink.Emit(event.TurnStarted{TurnID: "t2"})

	if batch := next(t, batches); len(batch.Events) == 0 {
		t.Error("the pump sent a batch with nothing in it")
	}
}

// TestACancelledPumpTakesNothing: with the context ended and a wake-up pending a select may pick either, so it is asked
// many times.
func TestACancelledPumpTakesNothing(t *testing.T) {
	t.Parallel()
	for range 200 {
		sink := event.NewChannelSink()
		sink.Emit(event.TurnStarted{TurnID: "t1"})
		ctx, stop := context.WithCancel(context.Background())
		stop()
		newPump(sink, func(tea.Msg) { t.Error("a cancelled pump sent a batch") }).run(ctx)
		if got := len(sink.Drain()); got != 1 {
			t.Fatalf("a cancelled pump left %d events, want the one that was queued", got)
		}
	}
}

// TestThePumpStopsWithItsContext, because a goroutine reading a channel outlives the program otherwise.
func TestThePumpStopsWithItsContext(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	batches, stop := collectInto(t, sink)

	sink.Emit(event.TurnStarted{TurnID: "t1"})
	_ = next(t, batches)

	stop()
	// Nothing further is sent: the pump has returned. A second emit must not panic on a send to a dead reader, and the
	// program must not receive a batch it did not ask for.
	sink.Emit(event.TurnStarted{TurnID: "t2"})
	select {
	case unexpected := <-batches:
		t.Fatalf("the pump sent %d events after its context ended", len(unexpected.Events))
	case <-time.After(50 * time.Millisecond):
	}
}

// TestAModelCountsBatchesAndLosses: the view is where the criterion becomes visible.
func TestAModelCountsBatchesAndLosses(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{now: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)}
	model := newModel(Options{Now: clock.Now})

	updated, _ := model.Update(batchMsg{
		Events: []event.Event{event.TurnStarted{}, event.Notice{}},
		Lost:   3,
	})
	view := updated.View().Content

	if !strings.Contains(view, "2 event(s)") {
		t.Errorf("the view does not count the events: %q", view)
	}
	if !strings.Contains(view, "3 lost") {
		t.Errorf("the view does not report the loss: %q", view)
	}
}

// TestTheProgramDrainsItsSink wires the pump the way Run does, which the other cases here do not cover: they drive
// newPump directly, so deleting the wiring in Run left the package green.
//
// What it can assert is that a program given a sink starts, is stopped by its context and returns cleanly — the wiring
// is exercised, and a deadlock would hang it. What it cannot assert headlessly is that a particular event reached the
// view: a bytes.Buffer is not a terminal, so renderer frames are not something a test may depend on. Delivery itself is
// covered one layer down, in the pump tests.
func TestTheProgramDrainsItsSink(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{In: strings.NewReader(""), Out: &out, Now: time.Now, Sink: sink, Width: 80, Height: 24})
	}()

	sink.Emit(event.TurnStarted{TurnID: "t1"})
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a cancelled program with a sink returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the program did not stop; this timeout is the subject")
	}
}
