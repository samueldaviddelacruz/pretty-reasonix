// White-box: only this package can declare an event kind, and a kind nobody has listed is the subject.
//
//nolint:testpackage // eventKind is unexported
package event

import "testing"

// unlisted stands for a kind added to the package after the drop policy was written.
type unlisted struct{}

func (unlisted) eventKind() string { return "unlisted" }

// TestAKindNobodyListedIsDelivered: a new kind is kept until somebody decides it may be lost. The other default would
// lose it silently, under load only.
func TestAKindNobodyListedIsDelivered(t *testing.T) {
	t.Parallel()
	sink := NewChannelSink()
	for range SinkBufferSize {
		sink.Emit(TextDelta{})
	}
	sink.Emit(unlisted{})
	events := sink.Drain()
	if _, ok := events[len(events)-1].(unlisted); !ok {
		t.Errorf("the last event is %T, so a kind nobody listed was dropped", events[len(events)-1])
	}
}
