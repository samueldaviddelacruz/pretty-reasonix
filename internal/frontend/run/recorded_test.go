//go:build e2e

// Package run holds the two-frontend end-to-end test. It must live in this package rather than in e2e/:
// it drives the headless printer, which is unexported here, so the test has to be in the same package.
// The fake provider below is deliberately a small copy of e2e/e2e_test.go's fake rather than a shared
// helper: e2e is a different package (and is not imported by the internal tree), so sharing it would
// mean either exporting test helpers from e2e — production code gaining a test seam — or moving the
// printer. It stays a copy, with the same shape, and both carry a header comment saying so.
//
//nolint:testpackage // white-box on purpose: the printer is unexported
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/assembly"
	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/frontend/tui"
)

// This file is criterion 6 of E20-T2: one multi-round turn — text, tool call, text — is recorded
// from the real controller, and the same recorded events are fed to the headless printer and to the
// TUI reducer. Both show both texts, in order. No event in this test is built by hand: every event
// comes from the real engine running a real tool against a real file in a temp workspace.

// recordedFake is the only thing the real path does not own: a scripted model. Everything else —
// configuration loading, assembly, the controller, the tool, the events — is production code.
type recordedFake struct {
	name   string
	script *recordedScript
}

func (p *recordedFake) Name() string { return p.name }

func (p *recordedFake) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	p.script.mu.Lock()
	p.script.requests = append(p.script.requests, req)
	if len(p.script.rounds) == 0 {
		p.script.mu.Unlock()
		return nil, errors.New("the script ran out of answers")
	}
	chunks := p.script.rounds[0]
	p.script.rounds = p.script.rounds[1:]
	p.script.mu.Unlock()

	out := make(chan provider.Chunk, len(chunks))
	go func() {
		defer close(out)
		for _, chunk := range chunks {
			select {
			case <-ctx.Done():
				return
			case out <- chunk:
			}
		}
	}()
	return out, nil
}

type recordedScript struct {
	mu       sync.Mutex
	rounds   [][]provider.Chunk
	requests []provider.Request
}

func buildRecordedFake(cfg provider.Config) (provider.Provider, error) {
	scriptsMu.Lock()
	script := scripts[cfg.Name]
	scriptsMu.Unlock()
	if script == nil {
		return nil, fmt.Errorf("no script registered for provider %q", cfg.Name)
	}
	return &recordedFake{name: cfg.Name, script: script}, nil
}

var (
	scriptsMu sync.Mutex
	scripts   = map[string]*recordedScript{}
	seq       int
)

// recordingSink captures every event the engine emits, in order.
type recordingSink struct {
	mu     sync.Mutex
	events []event.Event
}

func (s *recordingSink) Emit(e event.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *recordingSink) recorded() []event.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]event.Event(nil), s.events...)
}

func TestRecordedMultiRoundTurnDrivesBothRenderers(t *testing.T) {
	err := provider.Register("recorded-fake", buildRecordedFake)
	if err != nil && !errors.Is(err, provider.ErrDuplicateKind) {
		t.Fatalf("registering the fake provider: %v", err)
	}

	scriptsMu.Lock()
	seq++
	name := fmt.Sprintf("recorded-fake-%d", seq)
	script := &recordedScript{rounds: [][]provider.Chunk{
		{
			provider.TextChunk{Text: "first text"},
			provider.ToolCallChunk{Call: provider.ToolCall{ID: "call_1", Name: "read_file", Arguments: `{"path":"hello.txt"}`}},
			provider.UsageChunk{Usage: provider.Usage{InputTokens: 11, OutputTokens: 3, FinishReason: "tool_use"}},
			provider.DoneChunk{},
		},
		{
			provider.TextChunk{Text: "second text"},
			provider.UsageChunk{Usage: provider.Usage{InputTokens: 11, OutputTokens: 3, FinishReason: "stop"}},
			provider.DoneChunk{},
		},
	}}
	scripts[name] = script
	scriptsMu.Unlock()

	home := t.TempDir()
	t.Setenv(config.HomeEnvVar, home)
	workspace := t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(workspace, "hello.txt"), []byte("hello from the tool\n"), 0o600); writeErr != nil {
		t.Fatalf("writing the workspace file: %v", writeErr)
	}

	body := fmt.Sprintf(`default_model = "%s"

[[providers]]
name = "%s"
kind = "recorded-fake"
base_url = "http://127.0.0.1:1/"
models = ["scripted-model"]
`, name, name)
	if writeErr := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); writeErr != nil {
		t.Fatalf("writing config: %v", writeErr)
	}

	rec := &recordingSink{}
	run, err := assembly.Build(assembly.Options{
		Root: workspace,
		Sink: rec,
		Now:  time.Now(),
	})
	if err != nil {
		t.Fatalf("assembling the run: %v", err)
	}
	defer run.Close()

	control, err := run.Controller.Run(context.Background(), agent.TurnInput{Text: "read hello.txt"})
	if err != nil {
		t.Fatalf("starting the turn: %v", err)
	}
	<-control.Done()

	events := rec.recorded()
	if len(events) == 0 {
		t.Fatal("the turn emitted no events")
	}

	// The recorded events must actually contain both texts: the recording is real.
	var sawFirst, sawSecond bool
	for _, e := range events {
		if typed, ok := e.(event.TextDelta); ok {
			if typed.Text == "first text" {
				sawFirst = true
			}
			if typed.Text == "second text" {
				sawSecond = true
			}
		}
	}
	if !sawFirst || !sawSecond {
		t.Fatalf("the recording carries first text: %v, second text: %v", sawFirst, sawSecond)
	}

	// Feed the same recorded events to the headless printer and assert its stdout exactly: both
	// texts in order, the tool row between them, nothing else.
	var out, errBuf strings.Builder
	p := &printer{stdout: &out, stderr: &errBuf}
	for _, e := range events {
		p.Emit(e)
	}
	if stdout := out.String(); stdout != "first text\n[tool] ok\nsecond text\n" {
		t.Fatalf("headless printer output = %q, want %q", stdout, "first text\n[tool] ok\nsecond text\n")
	}

	// Feed the same recorded events to the headless printer with quiet set, and assert stdout is
	// exactly the final answer: the events come from the real controller, so this is the point of
	// this file.
	var qOut, qErr strings.Builder
	q := &printer{stdout: &qOut, stderr: &qErr, quiet: true}
	for _, e := range events {
		q.Emit(e)
	}
	if stdout := qOut.String(); stdout != "second text\n" {
		t.Fatalf("quiet headless printer output = %q, want %q", stdout, "second text\n")
	}

	// Feed the same recorded events to the TUI reducer, one at a time, and check the streamed text
	// reaches a row before the commit: a frontend that renders deltas is only a preview of the commit.
	r := tui.NewReducer()
	streamed := false
	for _, e := range events {
		r.Apply(e)
		if typed, ok := e.(event.TextDelta); ok && typed.Text == "first text" {
			streamed = true
			found := false
			for _, row := range r.Rows() {
				if row.Kind == tui.RowSay && strings.Contains(row.Text, "first text") {
					found = true
					if row.Settled {
						t.Fatalf("the streamed row is already settled: %+v", row)
					}
				}
			}
			if !found {
				t.Fatalf("the streamed row never reached the reducer: %+v", r.Rows())
			}
		}
	}
	if !streamed {
		t.Fatal("the recording carried no streamed text")
	}

	// The exact transcript, in order: user, say, usage, tool, say, usage. Both texts appear in the
	// say rows, and the tool row carries the tool's output.
	type want struct {
		kind tui.RowKind
		text string
	}
	wantRows := []want{
		{tui.RowUser, "read hello.txt"},
		{tui.RowSay, "first text"},
		{tui.RowUsage, "11 in · 3 out · 0 cached"},
		{tui.RowTool, "     1→hello from the tool\n"},
		{tui.RowSay, "second text"},
		{tui.RowUsage, "11 in · 3 out · 0 cached"},
	}
	rows := r.Rows()
	if len(rows) != len(wantRows) {
		t.Fatalf("reducer rows = %+v, want %d rows: %+v", rows, len(wantRows), wantRows)
	}
	for i, w := range wantRows {
		if rows[i].Kind != w.kind || rows[i].Text != w.text {
			t.Fatalf("row %d = (kind %v, text %q), want (kind %v, text %q)",
				i, rows[i].Kind, rows[i].Text, w.kind, w.text)
		}
	}
}
