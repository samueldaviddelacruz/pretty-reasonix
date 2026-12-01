package event_test

import (
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"pretty-reasonix/internal/contract/event"
)

// full returns a sink whose queue holds exactly SinkBufferSize deltas and has lost nothing yet.
func full() *event.ChannelSink {
	sink := event.NewChannelSink()
	for i := range event.SinkBufferSize {
		sink.Emit(event.TextDelta{TurnID: "t", Text: strconv.Itoa(i)})
	}
	return sink
}

// TestOnlyCoalescibleEventsAreDropped is E10-T12's first criterion, one event kind at a time. A lost delta is corrected by
// the commit that follows it; a lost TurnDone, commit or approval is corrected by nothing.
func TestOnlyCoalescibleEventsAreDropped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		event     event.Event
		droppable bool
	}{
		{event.TextDelta{TurnID: "late"}, true},
		{event.ReasoningDelta{TurnID: "late"}, true},
		{event.ToolProgress{CallID: "late"}, true},
		{event.UsageReported{TurnID: "late"}, true},
		{event.TurnStarted{TurnID: "late"}, false},
		{event.TurnDone{TurnID: "late"}, false},
		{event.MessageCommitted{TurnID: "late"}, false},
		{event.ToolCallStarted{TurnID: "late"}, false},
		{event.ToolDispatched{TurnID: "late"}, false},
		{event.ToolResult{CallID: "late"}, false},
		{event.ApprovalRequested{CallID: "late"}, false},
		{event.ApprovalDecided{CallID: "late"}, false},
		{event.AskRequested{ItemID: "late"}, false},
		{event.Notice{Code: "late"}, false},
		{event.TodoStateChanged{}, false},
		{event.CompactionStarted{TurnID: "late"}, false},
		{event.CompactionCommitted{TurnID: "late"}, false},
	} {
		t.Run(fmt.Sprintf("%T", tc.event), func(t *testing.T) {
			t.Parallel()
			sink := full()
			sink.Emit(tc.event)

			delivered := false
			for _, e := range sink.Drain() {
				if reflect.DeepEqual(e, tc.event) {
					delivered = true
				}
			}
			if delivered == tc.droppable {
				t.Errorf("behind a full queue, delivered is %v and droppable is %v", delivered, tc.droppable)
			}
			want := int64(0)
			if tc.droppable {
				want = 1
			}
			if got := sink.TotalDropped(); got != want {
				t.Errorf("%d counted as lost, want %d", got, want)
			}
		})
	}
}

// TestEventsArriveInTheOrderTheyWereEmitted: delivering a lifecycle event outside the bound must not deliver it early, or
// a turn would end before the text it produced.
func TestEventsArriveInTheOrderTheyWereEmitted(t *testing.T) {
	t.Parallel()
	sink := full()
	sink.Emit(event.MessageCommitted{TurnID: "t", ItemID: "i"})
	sink.Emit(event.TextDelta{TurnID: "t", Text: "lost"})
	sink.Emit(event.TurnDone{TurnID: "t"})

	events := sink.Drain()
	if len(events) < event.SinkBufferSize+2 {
		t.Fatalf("%d events, want the %d deltas, the commit and the end", len(events), event.SinkBufferSize)
	}
	for i := range event.SinkBufferSize {
		if delta, ok := events[i].(event.TextDelta); !ok || delta.Text != strconv.Itoa(i) {
			t.Fatalf("event %d is %+v, want delta %d", i, events[i], i)
		}
	}
	if _, ok := events[event.SinkBufferSize].(event.MessageCommitted); !ok {
		t.Errorf("%T follows the deltas, want the commit", events[event.SinkBufferSize])
	}
	if _, ok := events[event.SinkBufferSize+1].(event.TurnDone); !ok {
		t.Errorf("%T follows the commit, want the end of the turn", events[event.SinkBufferSize+1])
	}
}

// TestADrainMakesRoomAgain: the bound is on what is queued, not on what was ever emitted.
func TestADrainMakesRoomAgain(t *testing.T) {
	t.Parallel()
	sink := full()
	sink.Drain()
	for range event.SinkBufferSize {
		sink.Emit(event.TextDelta{TurnID: "t"})
	}
	if got := sink.TotalDropped(); got != 0 {
		t.Errorf("%d lost after a drain emptied the queue", got)
	}
	sink.Emit(event.TextDelta{TurnID: "t"})
	if got := sink.TotalDropped(); got != 1 {
		t.Errorf("%d lost with one delta over the bound, want 1", got)
	}
}

// TestAnEmptySinkDrainsToNothing: no events and no notice, however often it is asked.
func TestAnEmptySinkDrainsToNothing(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	for range 2 {
		if events := sink.Drain(); len(events) != 0 {
			t.Errorf("an empty sink drained to %+v", events)
		}
	}
}

// TestReadyWakesAReader: one pending wake-up stands for everything queued, and it arrives again for what comes later.
func TestReadyWakesAReader(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	select {
	case <-sink.Ready():
		t.Fatal("a sink nothing was emitted to woke its reader")
	default:
	}
	for range 2 {
		sink.Emit(event.TurnStarted{TurnID: "t"})
		sink.Emit(event.TurnDone{TurnID: "t"})
		select {
		case <-sink.Ready():
		default:
			t.Fatal("events are queued and the reader was not woken")
		}
		if got := len(sink.Drain()); got != 2 {
			t.Fatalf("the wake-up stood for %d events, want both", got)
		}
	}
}

// TestADrainedSliceIsTheCallers: what a drain returned must survive what is emitted after it.
func TestADrainedSliceIsTheCallers(t *testing.T) {
	t.Parallel()
	sink := event.NewChannelSink()
	sink.Emit(event.TurnStarted{TurnID: "first"})
	first := sink.Drain()
	sink.Emit(event.TurnStarted{TurnID: "second"})
	sink.Drain()
	if want := (event.TurnStarted{TurnID: "first"}); first[0] != want {
		t.Errorf("a later emit changed a drained event to %+v", first[0])
	}
}
