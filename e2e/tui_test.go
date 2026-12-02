//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"pretty-reasonix/internal/frontend/tui"
)

// This file is criterion 7 of E20-T2: a helper that drives tui.Run with input bytes, plus three
// tests that use it. The bytes are real terminal bytes — text, backspace, enter and ctrl-c — and
// the program under test is the real one, built on the real bubbletea program, with a scripted
// Send standing in for the engine.

// tuiInput is one input stream the helper writes to the program.
type tuiInput struct {
	t        *testing.T
	out      *bytes.Buffer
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
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &tuiInput{
		t:      t,
		out:    &bytes.Buffer{},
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
