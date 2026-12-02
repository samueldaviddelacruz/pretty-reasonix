package agent_test

import (
	"context"
	"testing"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/model"
	"pretty-reasonix/internal/session"
)

// TestAFailedSaveIsReportedDuringTheTurn is E9-T13: a session that stops saving says so when it happens, not at exit.
//
// The log is closed underneath the transcript as soon as the turn starts, which is what a revoked descriptor or a full
// disk looks like from the controller: the input reached the log and nothing after it will. The notice must arrive
// before the turn ends, and the run's own Close — the only place the failure used to surface — is never reached.
func TestAFailedSaveIsReportedDuringTheTurn(t *testing.T) {
	t.Parallel()
	transcript, err := session.NewPersistent(session.NewLayout(t.TempDir(), "sess-unsaved"))
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	sink := &recorder{}
	sink.onEmit = func(e event.Event) {
		// Emit runs on the turn's goroutine, so closing here happens between two of its appends without a race.
		if _, started := e.(event.TurnStarted); started {
			_ = transcript.Close()
		}
	}
	p := &scriptedProvider{answers: [][]provider.Chunk{textAnswer("first"), textAnswer("second")}}
	c, err := agent.NewController(agent.Deps{
		Provider:   p,
		Transcript: transcript,
		Sink:       sink,
		Policy:     agent.Policy{Model: model.Model{Provider: "scripted", Name: "m"}},
	})
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}

	for _, text := range []string{"one", "two"} {
		control, runErr := c.Run(context.Background(), agent.TurnInput{Text: text})
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
		<-control.Done()
	}

	events := sink.all()
	notices, firstDone, noticeAt := 0, -1, -1
	for i, e := range events {
		switch typed := e.(type) {
		case event.Notice:
			if typed.Code != event.CodeSessionWriteFailed {
				continue
			}
			notices++
			noticeAt = i
			if typed.Level != event.NoticeWarn {
				t.Errorf("the notice is at level %q, want %q", typed.Level, event.NoticeWarn)
			}
			if typed.Text == "" {
				t.Error("the notice does not say what failed")
			}
		case event.TurnDone:
			if firstDone < 0 {
				firstDone = i
			}
		}
	}
	if notices != 1 {
		t.Fatalf("%d %s notices across two turns, want exactly one", notices, event.CodeSessionWriteFailed)
	}
	if noticeAt > firstDone {
		t.Errorf("the notice arrived at event %d, after the first turn ended at %d", noticeAt, firstDone)
	}
}
