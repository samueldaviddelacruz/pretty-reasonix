package event

import (
	"strconv"
	"sync"
)

// SinkBufferSize is how many events a ChannelSink holds before it starts dropping.
//
// It is one of the two buffers sanctioned by GO-STANDARDS.md §7: the engine must never block on a slow
// frontend, so back-pressure in this direction is the wrong trade. 256 is well over one turn's worth of events and under a megabyte of memory, so a frontend that has genuinely stopped is detectable
// while a merely slow one is not punished.
//
// What may be dropped: only TextDelta, ReasoningDelta, ToolProgress and UsageReported — the events a later commit or a
// newer state corrects. Dropping one costs nothing, because the commit corrects it. Every other event is always
// delivered, including a kind added to the package later: the policy is a whitelist of coalescible kinds, not a
// blacklist of droppable ones, so a new kind is kept until a reader proves it is safe to drop.
const SinkBufferSize = 256

// Sink is a consumer of engine events.
//
// Emit must not block. A frontend that cannot keep up loses events rather than pushing back-pressure
// onto the model, because a stalled loop is worse than a missing row.
//
// The engine calls Emit once at a time, even while tools run in parallel, so a sink needs no locking to
// protect itself from the engine. It may call back into the controller from inside Emit.
type Sink interface {
	Emit(Event)
}

// ChannelSink is a Sink over a mutex-guarded queue, for a frontend that drains on its own goroutine.
type ChannelSink struct {
	mu      sync.Mutex
	queue   []Event
	dropped int64
	total   int64
	wake    chan struct{}
}

// NewChannelSink makes a sink whose buffer a frontend drains from its own goroutine.
func NewChannelSink() *ChannelSink {
	return &ChannelSink{wake: make(chan struct{}, 1)}
}

// droppable reports whether e may be lost when the queue is full. Any kind not in this whitelist is kept.
func droppable(e Event) bool {
	switch e.(type) {
	case TextDelta, ReasoningDelta, ToolProgress, UsageReported:
		return true
	}
	return false
}

// Emit never blocks: a full queue counts a loss for a droppable event, and the next event that lands carries a notice
// saying how many were lost in the meantime.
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
	// One pending wake-up stands for everything queued, so a reader that has not yet been told is told once.
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Ready is the wake-up channel, the same one on every call. It holds at most one pending wake-up, which stands for
// everything queued.
func (s *ChannelSink) Ready() <-chan struct{} { return s.wake }

// Drain takes everything queued, in the order it was emitted. If events were lost and not yet reported, one Notice
// (warning, code "event.dropped", naming the count) is added at the end and the pending count is reset. The returned
// slice belongs to the caller; a later Emit or Drain never changes it.
func (s *ChannelSink) Drain() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 && s.dropped == 0 {
		return nil
	}
	out := make([]Event, 0, len(s.queue)+1)
	out = append(out, s.queue...)
	s.queue = s.queue[:0]
	// Reset the pending count only once the notice is formed, so a later drain cannot report the same loss twice.
	if s.dropped > 0 {
		notice := Notice{
			Level: NoticeWarn,
			Code:  "event.dropped",
			Text:  "Dropped " + strconv.FormatInt(s.dropped, 10) + " events",
		}
		out = append(out, notice)
		s.dropped = 0
	}
	return out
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
