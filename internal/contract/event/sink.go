package event

import (
	"strconv"
	"sync"
)

// SinkBufferSize is how many events a ChannelSink holds before it starts dropping streaming deltas.
//
// It is one of the two buffers sanctioned by GO-STANDARDS.md §7: the engine must never block on a slow
// frontend, so back-pressure in this direction is the wrong trade. 256 is well over one turn's worth
// of events and under a megabyte of memory, so a frontend that has genuinely stopped is detectable
// while a merely slow one is not punished.
//
// The drop policy: with this many events queued, TextDelta, ReasoningDelta, ToolProgress and
// UsageReported are refused and counted, because a later commit, result or total corrects them. Every
// other event is queued past the bound and always delivered, because nothing corrects a lost end of a
// turn or a lost approval. The droppable kinds are the ones listed, so a kind added later is kept until
// somebody decides otherwise.
const SinkBufferSize = 256

// Sink is a consumer of engine events.
//
// Emit must not block. A frontend that cannot keep up loses streaming deltas (see SinkBufferSize)
// rather than pushing back-pressure onto the model, because a stalled loop is worse than a preview with
// a gap in it.
//
// The engine calls Emit once at a time, even while tools run in parallel, so a sink needs no locking to
// protect itself from the engine. It may call back into the controller from inside Emit.
type Sink interface {
	Emit(Event)
}

// ChannelSink is a Sink over a mutex-guarded queue, for a frontend that drains on its own goroutine.
type ChannelSink struct {
	// wake holds at most one pending wake-up, which stands for everything queued.
	wake chan struct{}
	// mu guards everything below.
	mu    sync.Mutex
	queue []Event
	// dropped is what has been lost and not yet reported; the notice resets it.
	dropped int64
	// total is never reset. A frontend that wants to say "N events were lost" needs a number it can trust; dropped is
	// the pending count, which the notice resets, so summing it counts the same loss twice or misses it entirely
	// depending on when the read lands. Both exist because they answer different questions.
	total int64
}

// NewChannelSink makes a sink whose queue a frontend drains from its own goroutine.
func NewChannelSink() *ChannelSink {
	return &ChannelSink{wake: make(chan struct{}, 1)}
}

// droppable reports whether e may be lost when the queue is full, as the policy on SinkBufferSize says.
func droppable(e Event) bool {
	switch e.(type) {
	case TextDelta, ReasoningDelta, ToolProgress, UsageReported:
		return true
	}
	return false
}

// Emit never blocks: with the queue full a droppable event is counted as lost, and the next Drain says how many were.
func (s *ChannelSink) Emit(e Event) {
	s.mu.Lock()
	if len(s.queue) >= SinkBufferSize && droppable(e) {
		s.dropped++
		s.total++
		s.mu.Unlock()
		return
	}
	s.queue = append(s.queue, e)
	s.mu.Unlock()
	// After the event is queued, never before: a reader woken first could drain without it and wait for good.
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Ready is the wake-up channel, the same one on every call. It holds at most one pending wake-up, which stands for
// everything queued.
func (s *ChannelSink) Ready() <-chan struct{} { return s.wake }

// Drain takes everything queued, in the order it was emitted. If events were lost and not yet reported, one warning
// naming the count is added at the end and the pending count is reset. The returned slice belongs to the caller; a later
// Emit or Drain never changes it.
func (s *ChannelSink) Drain() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Handed over rather than copied or reused: the sink keeps no reference, so the slice is the caller's and the
	// events in it can be collected once the caller is done.
	events := s.queue
	s.queue = nil
	if s.dropped > 0 {
		events = append(events, Notice{
			Level: NoticeWarn,
			Code:  "event.dropped",
			Text:  "Dropped " + strconv.FormatInt(s.dropped, 10) + " events",
		})
		s.dropped = 0
	}
	return events
}

// TotalDropped is every event this sink has ever lost, which is the only number a frontend may accumulate.
func (s *ChannelSink) TotalDropped() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// Dropped is how many events are lost and not yet reported.
func (s *ChannelSink) Dropped() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}
