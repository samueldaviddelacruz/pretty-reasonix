package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"

	"pretty-reasonix/internal/contract/event"
)

// batchMsg is every event the engine produced since the last update, delivered as one message.
//
// One message rather than one per event, because a render is the most expensive thing a terminal frontend does: a
// burst of fifty deltas would otherwise cost fifty renders, and each would be thrown away by the next. The pump does
// the same work either way; only the redraws collapse.
type batchMsg struct {
	Events []event.Event
	// Lost is every event the sink has dropped so far, not the ones lost in this batch.
	//
	// A total rather than a delta, because the sink's pending count is reset by the notice it emits: reading that as a
	// per-batch number would count the same loss twice or miss it, depending on whether the read landed before or
	// after. A total is idempotent to store, and the model stores it rather than adding to it.
	Lost int64
}

// pump drains a sink and hands the program one message per burst.
//
// It runs on its own goroutine, which is what keeps the engine from ever waiting on a renderer: the sink queues or drops
// rather than blocks, and this side catches up as fast as the program will take messages.
type pump struct {
	sink *event.ChannelSink
	// send is the way in. A function rather than a *tea.Program so a test can collect what would have been sent
	// without running a terminal program to do it.
	send func(tea.Msg)
}

// newPump wires a pump to a sink and a destination.
func newPump(sink *event.ChannelSink, send func(tea.Msg)) *pump {
	return &pump{sink: sink, send: send}
}

// run forwards events until the context ends. It never returns an error: a frontend that cannot be told what happened
// has nothing to do with the failure, and the caller's cancellation is the only way out.
func (p *pump) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.sink.Ready():
		}
		// Asked again, because a select with both ready picks either: a pump told to stop must not take one more batch
		// from a sink its successor may already be draining.
		if ctx.Err() != nil {
			return
		}
		batch := p.sink.Drain()
		if len(batch) == 0 {
			// An earlier drain already took what this wake-up announced.
			continue
		}
		p.send(batchMsg{Events: batch, Lost: p.sink.TotalDropped()})
	}
}
