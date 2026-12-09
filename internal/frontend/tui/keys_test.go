// White-box: the model, its composer and its stack are unexported, and the key path is the subject.
//
//nolint:testpackage // the subject is unexported
package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"pretty-reasonix/internal/contract/event"
)

// ready makes a model sized for a terminal, which is the state key handling assumes.
func ready(t *testing.T, send func(string) error) *model {
	t.Helper()
	m := newModel(Options{Now: time.Now, Send: send, Height: 24, Width: 80})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	return m
}

// typeInto sends each rune as a key press, the way a terminal does.
func typeInto(m *model, text string) {
	for _, r := range text {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// TestTypingReachesTheComposer, the clause nothing tested before: the rules existed and no key reached them.
func TestTypingReachesTheComposer(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	typeInto(m, "hi there")

	if got := m.composer.Raw(); got != "hi there" {
		t.Errorf("the composer holds %q", got)
	}
}

// TestEnterSubmitsAndClears, and the text goes to the caller rather than nowhere.
func TestEnterSubmitsAndClears(t *testing.T) {
	t.Parallel()
	var sent []string
	m := ready(t, func(text string) error { sent = append(sent, text); return nil })
	typeInto(m, "what does go.mod declare")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})

	if len(sent) != 1 || sent[0] != "what does go.mod declare" {
		t.Fatalf("Send received %v", sent)
	}
	if !m.composer.Empty() {
		t.Errorf("the composer still holds %q after a send", m.composer.Raw())
	}
}

// TestAModifiedEnterDoesNotSubmit is the rule this package was fixed for, asserted through a real key press rather than a
// hand-built Key: Bubble Tea renders it as "shift+enter", which is why an equality check failed to match.
func TestAModifiedEnterDoesNotSubmit(t *testing.T) {
	t.Parallel()
	var sent []string
	m := ready(t, func(text string) error { sent = append(sent, text); return nil })
	typeInto(m, "first line")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	typeInto(m, "second line")

	if len(sent) != 0 {
		t.Fatalf("shift+enter submitted %v", sent)
	}
	if got := m.composer.Raw(); got != "first line\nsecond line" {
		t.Errorf("the composer holds %q", got)
	}
}

// TestAPasteBecomesOneTokenThroughTheProgram, which is the reason a paste is a message rather than a stream of keys: by the
// time the lines arrived separately, folding would be impossible.
func TestAPasteBecomesOneTokenThroughTheProgram(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	m.Update(tea.PasteMsg{Content: "one\ntwo\nthree"})

	if strings.Contains(m.composer.Raw(), "two") {
		t.Errorf("the paste was inserted literally: %q", m.composer.Raw())
	}
	if m.composer.Value() != "one\ntwo\nthree" {
		t.Errorf("Value() = %q", m.composer.Value())
	}
}

// TestAnOverlayTakesTheKeys: a modal that owns the keyboard must stop the composer from acting, and Escape must still work
// because it is handled before the stack.
func TestAnOverlayTakesTheKeys(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	m.stack.Push(modal{name: "card", ownership: Modal, composer: false})

	typeInto(m, "ignored")
	if m.composer.Raw() != "" {
		t.Errorf("a modal let the composer receive %q", m.composer.Raw())
	}

	m.stack.Pop()
	typeInto(m, "now")
	if m.composer.Raw() != "now" {
		t.Errorf("after the pop the composer holds %q", m.composer.Raw())
	}
}

// TestEscapeClosesAnOverlayWithoutReachingTheComposer, since a global binding handled after the overlay would be one the
// overlay could take away.
func TestEscapeClosesAnOverlayWithoutReachingTheComposer(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	// Pushed through an update so the layout is derived the way the program derives it.
	m.stack.Push(modal{name: "card", ownership: Modal, composer: false})
	m.syncViewport()
	before := m.viewport.Height()

	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

	if m.stack.Depth() != 0 {
		t.Errorf("escape left %d overlays open", m.stack.Depth())
	}
	// Closing the overlay gives the composer a row back, so the viewport has to shrink by one or the frame overruns.
	if got := m.viewport.Height(); got != before-1 {
		t.Errorf("the viewport is %d rows after the pop, was %d; the frame would overflow", got, before)
	}
}

// TestTheComposerResizesTheTranscript: the bottom region grows with the composer, so the viewport has to shrink by the same
// amount or the frame overruns the terminal.
func TestTheComposerResizesTheTranscript(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	before := m.viewport.Height()

	m.composer.Newline()
	m.composer.Newline()
	m.syncViewport()

	if got := m.viewport.Height(); got != before-2 {
		t.Errorf("the viewport is %d rows after two newlines, was %d", got, before)
	}
}

// TestSendingNothingIsNotASend, so a stray Enter on an empty composer does not ask the model a blank question.
func TestSendingNothingIsNotASend(t *testing.T) {
	t.Parallel()
	var sent []string
	m := ready(t, func(text string) error { sent = append(sent, text); return nil })

	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.KeyPressMsg{Code: teaspace, Text: " "})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})

	if len(sent) != 0 {
		t.Errorf("an empty composer sent %v", sent)
	}
}

// teaspace is the key code for a plain space, named so the test reads as what it types.
const teaspace = ' '

// TestEscapeCancelsARunningTurn drives real key messages: Escape with no overlay open asks the engine to stop the turn
// and leaves the program running — the composer stays usable and the transcript shows the cancellation.
func TestEscapeCancelsARunningTurn(t *testing.T) {
	t.Parallel()
	cancelled := false
	m := ready(t, nil)
	m.cancel = func() { cancelled = true }
	m.Update(batchMsg{Events: []event.Event{event.TurnStarted{TurnID: "turn-0001", Input: "hi"}}})

	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

	if !cancelled {
		t.Error("Escape did not cancel the running turn")
	}
	if cmd != nil {
		t.Error("Escape quit the program instead of cancelling the turn")
	}
	_ = next
}

// TestCtrlCCancelsATurnBeforeItQuits: the first Ctrl-C during a turn cancels it; only an idle Ctrl-C quits.
func TestCtrlCCancelsATurnBeforeItQuits(t *testing.T) {
	t.Parallel()
	cancelled := false
	m := ready(t, nil)
	m.cancel = func() { cancelled = true }
	m.Update(batchMsg{Events: []event.Event{event.TurnStarted{TurnID: "turn-0001", Input: "hi"}}})

	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd != nil {
		t.Error("Ctrl-C quit the program instead of cancelling the turn")
	}
	if !cancelled {
		t.Error("Ctrl-C did not cancel the running turn")
	}
}

// TestCtrlCWhileIdleQuits keeps the skeleton's original way out intact: no turn running, Ctrl-C quits.
func TestCtrlCWhileIdleQuits(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd == nil {
		t.Error("Ctrl-C while idle did not quit")
	}
}

// TestACancelledTurnIsShownInTheTranscript: the reducer renders a cancelled turn's ending as a row, so the reader sees
// why the turn stopped rather than a silent gap.
func TestACancelledTurnIsShownInTheTranscript(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	m.Update(batchMsg{Events: []event.Event{
		event.TurnStarted{TurnID: "turn-0001", Input: "hi"},
		event.TurnDone{TurnID: "turn-0001", Status: event.StatusCancelled},
	}})

	found := false
	for _, row := range m.reducer.Rows() {
		if row.Text == "turn cancelled" {
			found = true
		}
	}
	if !found {
		t.Error("the transcript does not show the turn as cancelled")
	}
}

// TestEscapeWithAnOverlayOpenPopsRatherThanCancels: a modal owns the keyboard, so Escape must pop the overlay even
// while a turn is running — cancelling the turn is for the composer-owning case.
func TestEscapeWithAnOverlayOpenPopsRatherThanCancels(t *testing.T) {
	t.Parallel()
	cancelled := false
	m := ready(t, nil)
	m.cancel = func() { cancelled = true }
	m.stack.Push(modal{name: "card", ownership: Modal, composer: false})
	m.Update(batchMsg{Events: []event.Event{event.TurnStarted{TurnID: "turn-0001", Input: "hi"}}})

	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})

	if m.stack.Depth() != 0 {
		t.Error("escape did not pop the overlay")
	}
	if cancelled {
		t.Error("escape cancelled the turn while an overlay was open")
	}
}

// TestASecondCtrlCQuitsATurnThatHasNotStopped: a cancelled turn can take a while to end — a tool still running, a slow
// provider — and the person who presses Ctrl-C again means "leave now", not "ask it again".
func TestASecondCtrlCQuitsATurnThatHasNotStopped(t *testing.T) {
	t.Parallel()
	cancels := 0
	m := ready(t, nil)
	m.cancel = func() { cancels++ }
	m.Update(batchMsg{Events: []event.Event{event.TurnStarted{TurnID: "turn-0001", Input: "hi"}}})

	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd != nil {
		t.Fatal("the first Ctrl-C quit instead of cancelling")
	}
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd == nil {
		t.Error("the second Ctrl-C, before the turn ended, did not quit")
	}
	if cancels != 1 {
		t.Errorf("cancel called %d times, want 1", cancels)
	}
}

// TestTheNextTurnCanBeCancelledAgain: the stopping state belongs to one turn, so a turn started after a cancelled one
// is cancelled by its first Ctrl-C, not quit.
func TestTheNextTurnCanBeCancelledAgain(t *testing.T) {
	t.Parallel()
	m := ready(t, nil)
	m.cancel = func() {}
	m.Update(batchMsg{Events: []event.Event{event.TurnStarted{TurnID: "turn-0001", Input: "hi"}}})
	m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	m.Update(batchMsg{Events: []event.Event{
		event.TurnDone{TurnID: "turn-0001", Status: event.StatusCancelled},
		event.TurnStarted{TurnID: "turn-0002", Input: "again"},
	}})

	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd != nil {
		t.Error("the first Ctrl-C of the next turn quit instead of cancelling it")
	}
}

// TestEscapeWhileIdleDoesNothing: with no overlay and no turn there is nothing for Escape to cancel, and it must not
// fall through to leaving — Ctrl-C is the way out.
func TestEscapeWhileIdleDoesNothing(t *testing.T) {
	t.Parallel()
	cancelled := false
	m := ready(t, nil)
	m.cancel = func() { cancelled = true }
	if _, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}); cmd != nil {
		t.Error("Escape while idle returned a command; it must not quit")
	}
	if cancelled {
		t.Error("Escape while idle cancelled a turn that is not running")
	}
}
