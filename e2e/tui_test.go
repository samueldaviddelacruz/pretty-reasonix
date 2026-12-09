//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/frontend/tui"
)

// This file is criterion 7 of E20-T2: a helper that drives tui.Run with input bytes, plus three
// tests that use it. The bytes are real terminal bytes — text, backspace, enter and ctrl-c — and
// the program under test is the real one, built on the real bubbletea program, with a scripted
// Send standing in for the engine.

// tuiInput is one input stream the helper writes to the program.
type tuiInput struct {
	t        *testing.T
	out      *lockedBuffer
	inW      io.WriteCloser
	cancel   context.CancelFunc
	done     chan error
	send     chan string
	waitOnce sync.Once
	waitErr  error
}

// driveTUI starts the real program against a pipe, so the test can write real terminal bytes into
// it. The returned handle waits for one submitted message and then tears the program down.
func driveTUI(t *testing.T) *tuiInput {
	t.Helper()
	return driveTUIWith(t, nil)
}

// driveTUIWith is driveTUI with a hook that can change the options before the program starts, which is how a test puts
// a turn behind the program: a Sink to emit the turn's events into, and a Cancel to observe.
func driveTUIWith(t *testing.T, configure func(*tuiInput, *tui.Options)) *tuiInput {
	t.Helper()
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &tuiInput{
		t:      t,
		out:    &lockedBuffer{},
		inW:    inW,
		cancel: cancel,
		done:   make(chan error, 1),
		send:   make(chan string, 4),
	}
	options := tui.Options{
		In:  inR,
		Out: h.out,
		Now: time.Now,
		// A scripted send: every submitted message is captured, and the send succeeds unless the
		// test says otherwise.
		Send: func(text string) error {
			h.send <- text
			return nil
		},
		Width:  80,
		Height: 24,
	}
	if configure != nil {
		configure(h, &options)
	}
	go func() {
		h.done <- tui.Run(ctx, options)
	}()
	t.Cleanup(func() {
		cancel()
		inW.Close()
		if err := h.wait(); err != nil {
			t.Errorf("tui.Run returned %v", err)
		}
	})
	return h
}

// write sends the bytes to the program. It runs in a goroutine so that a write the program has
// already stopped reading does not hang the test.
func (h *tuiInput) write(b string) {
	h.t.Helper()
	go func() {
		_, _ = h.inW.Write([]byte(b))
	}()
}

// wait blocks until the program has returned and reports its result. It is safe to call from
// both the test and the cleanup: the first call consumes the result, the second reads it.
func (h *tuiInput) wait() error {
	h.waitOnce.Do(func() {
		select {
		case h.waitErr = <-h.done:
		case <-time.After(5 * time.Second):
			h.waitErr = errTimeout
		}
	})
	return h.waitErr
}

var errTimeout = errors.New("tui.Run did not return")

// awaitSend waits for one message to be submitted by the program.
func (h *tuiInput) awaitSend() string {
	h.t.Helper()
	select {
	case text := <-h.send:
		return text
	case <-time.After(5 * time.Second):
		h.t.Fatal("the program did not submit a message")
		return ""
	}
}

// TestTheComposerSubmitsOnEnter drives the real program with typed bytes and an enter key, and
// asserts the typed text reaches the send path — the whole input path, not just the composer.
func TestTheComposerSubmitsOnEnter(t *testing.T) {
	t.Parallel()
	h := driveTUI(t)
	h.write("hello" + "\r")
	if got := h.awaitSend(); got != "hello" {
		t.Errorf("sent %q, want %q", got, "hello")
	}
}

// TestAPastedMultiLineBlockIsSentWhole drives the real program with bracketed-paste bytes — the
// way a terminal sends a paste — and an enter, and asserts the whole block reaches the send path.
func TestAPastedMultiLineBlockIsSentWhole(t *testing.T) {
	t.Parallel()
	h := driveTUI(t)
	h.write("\x1b[200~line one\nline two\x1b[201~" + "\r")
	if got := h.awaitSend(); got != "line one\nline two" {
		t.Errorf("sent %q, want %q", got, "line one\nline two")
	}
}

// TestCtrlCQuitsTheProgram drives the real program with a ctrl-c byte and asserts it returns.
func TestCtrlCQuitsTheProgram(t *testing.T) {
	t.Parallel()
	h := driveTUI(t)
	h.write("\x03")
	// The program quits on ctrl-c: the Run goroutine returns.
	if err := h.wait(); err != nil {
		t.Fatalf("tui.Run returned %v, want nil", err)
	}
}

// lockedBuffer is the program's output, readable while the program is still writing it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p) //nolint:wrapcheck // a bytes.Buffer write does not fail
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// awaitOutput waits until the program has drawn text. A drawn frame is the program's own word that it has folded
// what came before it, so a key written after this is read after that state, not raced against it.
func (h *tuiInput) awaitOutput(text string) {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for !strings.Contains(h.out.String(), text) {
		select {
		case <-deadline:
			h.t.Fatalf("the program never drew %q", text)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// turnMarker is the input a scripted turn says it started with: distinct from anything typed, so seeing it drawn means
// the program has the turn, not just the composer's text.
const turnMarker = "turn-marker-started"

// withATurn puts a scripted turn behind the program: a send starts one, as the controller does, and a cancel is
// counted. stop says whether the cancelled turn then ends; a turn that does not stands for a tool still running.
func withATurn(cancels chan<- struct{}, stop bool) func(*tuiInput, *tui.Options) {
	return func(h *tuiInput, options *tui.Options) {
		sink := event.NewChannelSink()
		options.Sink = sink
		options.Send = func(text string) error {
			sink.Emit(event.TurnStarted{TurnID: "turn-0001", Input: turnMarker})
			h.send <- text
			return nil
		}
		options.Cancel = func() {
			cancels <- struct{}{}
			if stop {
				sink.Emit(event.TurnDone{TurnID: "turn-0001", Status: event.StatusCancelled})
			}
		}
	}
}

// awaitCancel waits for the program to ask the turn to stop.
func awaitCancel(t *testing.T, cancels <-chan struct{}) {
	t.Helper()
	select {
	case <-cancels:
	case <-time.After(5 * time.Second):
		t.Fatal("the program did not cancel the turn")
	}
}

// TestEscapeCancelsTheTurnAndTheProgramStaysOpen is E10-T13's first criterion through real bytes: an escape byte
// during a turn cancels it, the transcript says so, and the composer still sends.
func TestEscapeCancelsTheTurnAndTheProgramStaysOpen(t *testing.T) {
	t.Parallel()
	cancels := make(chan struct{}, 4)
	h := driveTUIWith(t, withATurn(cancels, true))

	h.write("hi\r")
	h.awaitSend()
	h.awaitOutput(turnMarker)
	h.write("\x1b")
	awaitCancel(t, cancels)
	h.awaitOutput("turn cancelled")

	h.write("next\r")
	if got := h.awaitSend(); got != "next" {
		t.Errorf("after the cancel the composer sent %q, want %q", got, "next")
	}
}

// TestCtrlCCancelsTheTurnThenQuits is the second criterion through real bytes, with a turn that does not end when
// asked: the first ctrl-c byte cancels and the program stays open, the second quits without asking again.
func TestCtrlCCancelsTheTurnThenQuits(t *testing.T) {
	t.Parallel()
	cancels := make(chan struct{}, 4)
	h := driveTUIWith(t, withATurn(cancels, false))

	h.write("hi\r")
	h.awaitSend()
	h.awaitOutput(turnMarker)
	h.write("\x03")
	awaitCancel(t, cancels)

	// Typed, not sent: the turn has not ended, and a send now would be refused by the controller. The text being drawn
	// is the proof the program read the key after the ctrl-c and kept running.
	h.write("still here")
	h.awaitOutput("still here")

	h.write("\x03")
	if err := h.wait(); err != nil {
		t.Fatalf("the second ctrl-c: tui.Run returned %v, want it to quit cleanly", err)
	}
	if extra := len(cancels); extra != 0 {
		t.Errorf("the second ctrl-c cancelled again (%d more), want it only to quit", extra)
	}
}
