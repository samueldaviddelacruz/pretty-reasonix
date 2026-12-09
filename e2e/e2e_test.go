//go:build e2e

package e2e_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/frontend/cli"
	"pretty-reasonix/internal/session"
)

// fakeProvider is the only thing the real command path does not own: a model that answers a scripted
// sequence of rounds. Everything else — argument parsing, configuration loading, assembly, the
// controller, the tools, the session log and the exit code — is the production code, so an e2e run
// is a run.
//
// Exit codes: this tier drives 0 (a clean turn), 1 (a provider or configuration failure) and 2 (a
// command line with nothing to do). Codes 3 and 4 are not produced by any code path yet — nothing
// in the current frontends returns them — so this tier cannot cover them. They are listed here so a
// reader looking for them in the e2e tier knows the gap is deliberate, not a miss.
type fakeProvider struct {
	name   string
	script *fakeScript
}

func (p *fakeProvider) Name() string { return p.name }

func (p *fakeProvider) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	p.script.mu.Lock()
	p.script.requests = append(p.script.requests, req)
	if len(p.script.rounds) == 0 {
		p.script.mu.Unlock()
		return nil, errors.New("the script ran out of answers")
	}
	chunks := p.script.rounds[0]
	p.script.rounds = p.script.rounds[1:]
	p.script.mu.Unlock()

	if p.script.gate != nil {
		// A scripted model that waits: the test closes the gate when it is ready for the turn to proceed.
		p.script.signalEntered()
		select {
		case <-p.script.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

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

// fakeScript is the scripted answer queue for one provider instance: the rounds left to answer and
// every request the fake has seen, in order. gate, when set, makes the next round wait for the test
// to close it; entered is closed each time a round begins, so a test can synchronise on it.
type fakeScript struct {
	mu       sync.Mutex
	rounds   [][]provider.Chunk
	requests []provider.Request
	gate     chan struct{}
	entered  chan struct{}
}

// signalEntered records that a round has begun: the channel is closed once, so a test waiting on
// it is waiting for the model to be reached.
func (s *fakeScript) signalEntered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entered != nil {
		close(s.entered)
		s.entered = nil
	}
}

func (s *fakeScript) requestsSeen() []provider.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

var (
	scriptsMu sync.Mutex
	scripts   = map[string]*fakeScript{}
	seq       int
)

// buildFake is the factory the registry calls with the kind's config. It resolves the script the
// test installed under the same name, because assembly names the provider and the test names the
// script with the same key.
func buildFake(cfg provider.Config) (provider.Provider, error) {
	scriptsMu.Lock()
	script := scripts[cfg.Name]
	scriptsMu.Unlock()
	if script == nil {
		return nil, fmt.Errorf("no script registered for provider %q", cfg.Name)
	}
	return &fakeProvider{name: cfg.Name, script: script}, nil
}

func registerFake(t *testing.T) {
	t.Helper()
	err := provider.Register("e2e-fake", buildFake)
	if err != nil && !errors.Is(err, provider.ErrDuplicateKind) {
		t.Fatalf("registering the fake provider: %v", err)
	}
}

// harness is one isolated home and workspace with a scripted model attached.
type harness struct {
	t         *testing.T
	home      string
	workspace string
	script    *fakeScript
	name      string
}

func newHarness(t *testing.T, rounds ...[]provider.Chunk) *harness {
	t.Helper()
	registerFake(t)

	scriptsMu.Lock()
	seq++
	name := fmt.Sprintf("e2e-fake-%d", seq)
	script := &fakeScript{rounds: rounds}
	scripts[name] = script
	scriptsMu.Unlock()

	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv(config.HomeEnvVar, home)
	writeConfig(t, home, name, "")

	return &harness{t: t, home: home, workspace: workspace, script: script, name: name}
}

// writeConfig writes the user configuration that names the fake provider. The caller may append
// extra TOML — a different api_key_env, an unknown kind — by passing it as the tail.
func writeConfig(t *testing.T, home, providerName, extra string) {
	t.Helper()
	body := fmt.Sprintf(`default_model = "%s"

[[providers]]
name = "%s"
kind = "e2e-fake"
base_url = "http://127.0.0.1:1/"
models = ["scripted-model"]
`, providerName, providerName)
	if extra != "" {
		body += extra
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
}

// run drives the real command path: arguments in, exit code out, with the process streams
// captured into buffers.
func (*harness) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf strings.Builder
	code := cli.Run(append([]string{"run"}, args...), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// sessions lists the session ids the runs created under the home, by the .events.jsonl files the
// layout leaves behind.
func (h *harness) sessions(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.home, "sessions"))
	if err != nil {
		t.Fatalf("listing sessions: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if name, ok := strings.CutSuffix(entry.Name(), ".events.jsonl"); ok {
			names = append(names, name)
		}
	}
	return names
}

// eventPaths returns the session's event log and canonical transcript inside the sessions dir.
func (h *harness) eventPaths(t *testing.T, sessionID string) (string, string) {
	t.Helper()
	dir := filepath.Join(h.home, "sessions")
	events := filepath.Join(dir, sessionID+".events.jsonl")
	canonical := filepath.Join(dir, sessionID+".jsonl")
	if _, err := os.Stat(events); err != nil {
		t.Fatalf("session %s has no event log: %v", sessionID, err)
	}
	if _, err := os.Stat(canonical); err != nil {
		t.Fatalf("session %s has no canonical transcript: %v", sessionID, err)
	}
	return events, canonical
}

// logMessages reads the on-disk session log the way the app does.
func (h *harness) logMessages(t *testing.T, sessionID string) []session.Message {
	t.Helper()
	events, canonical := h.eventPaths(t, sessionID)
	messages, err := session.ReadTranscript(events, canonical)
	if err != nil {
		t.Fatalf("reading session log: %v", err)
	}
	return messages
}

// assertDistinctIDs fails the test if any message in the log shares an id or has none: a continued or
// multi-round log must not show two messages as one.
func assertDistinctIDs(t *testing.T, messages []session.Message) {
	t.Helper()
	seen := map[string]bool{}
	for _, message := range messages {
		if message.ID == "" {
			t.Fatal("a message in the session log has no id")
		}
		if seen[message.ID] {
			t.Fatalf("message id %q appears twice in the session log", message.ID)
		}
		seen[message.ID] = true
	}
}

func textRound(parts ...string) []provider.Chunk {
	chunks := make([]provider.Chunk, 0, len(parts)+2)
	for _, part := range parts {
		chunks = append(chunks, provider.TextChunk{Text: part})
	}
	chunks = append(chunks, provider.UsageChunk{Usage: provider.Usage{InputTokens: 11, OutputTokens: 3, FinishReason: "stop"}})
	chunks = append(chunks, provider.DoneChunk{})
	return chunks
}

func toolCallRound(call provider.ToolCall) []provider.Chunk {
	return []provider.Chunk{
		provider.ToolCallChunk{Call: call},
		provider.UsageChunk{Usage: provider.Usage{InputTokens: 11, OutputTokens: 3, FinishReason: "tool_use"}},
		provider.DoneChunk{},
	}
}

func assistantTexts(messages []session.Message) []string {
	var out []string
	for _, message := range messages {
		if message.Role == provider.RoleAssistant {
			out = append(out, message.Content)
		}
	}
	return out
}

func userTasks(messages []session.Message) []string {
	var out []string
	for _, message := range messages {
		if message.Role == provider.RoleUser {
			out = append(out, message.Content)
		}
	}
	return out
}

// TestHeadlessRunAnswersAndRecordsASession is the ticket's headline scenario: a task in, an answer out,
// exit 0, and a session on disk that says the same thing.
//
//nolint:paralleltest // the harness sets PRX_HOME, which is process-wide, so tests sharing it cannot run at once
func TestHeadlessRunAnswersAndRecordsASession(t *testing.T) {
	h := newHarness(t, textRound("The answer is 4."))

	code, stdout, stderr := h.run(t, "what is 2+2?")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %s", code, stderr)
	}
	if stdout != "The answer is 4.\n" {
		t.Fatalf("stdout = %q, want the answer printed exactly once and nothing else", stdout)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want it to be empty", stderr)
	}

	requests := h.script.requestsSeen()
	if len(requests) != 1 {
		t.Fatalf("the model saw %d requests, want 1", len(requests))
	}
	// The controller appends an execution-policy notice before the turn, so the task is one of the
	// user messages, not necessarily the only one.
	var requestTasks []string
	for _, message := range requests[0].Messages {
		if message.Role == provider.RoleUser {
			requestTasks = append(requestTasks, message.Content)
		}
	}
	if !slices.Contains(requestTasks, "what is 2+2?") {
		t.Fatalf("the request carried %v user messages, want it to contain the task", requestTasks)
	}

	sessions := h.sessions(t)
	if len(sessions) != 1 {
		t.Fatalf("sessions created = %v, want exactly one", sessions)
	}
	messages := h.logMessages(t, sessions[0])
	if got := userTasks(messages); !slices.Contains(got, "what is 2+2?") {
		t.Fatalf("session log user messages = %v, want it to contain the task", got)
	}
	if got := assistantTexts(messages); len(got) != 1 || got[0] != "The answer is 4." {
		t.Fatalf("session log assistant messages = %v, want [The answer is 4.]", got)
	}

	// The log file on disk carries the answer, read as bytes rather than through the same reader the app
	// uses, so a reader/writer bug cannot hide the fact that nothing was written.
	events, _ := h.eventPaths(t, sessions[0])
	body, err := os.ReadFile(events)
	if err != nil {
		t.Fatalf("reading the event log: %v", err)
	}
	if !strings.Contains(string(body), "The answer is 4.") {
		t.Fatalf("event log does not contain the answer: %s", body)
	}
}

// TestHeadlessRunExecutesAToolRoundTrip drives a tool call through the real loop: the model asks for
// read_file, the tool runs against the workspace, and the result is fed back to the model for a
// second round.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunExecutesAToolRoundTrip(t *testing.T) {
	h := newHarness(t,
		toolCallRound(provider.ToolCall{ID: "call_1", Name: "read_file", Arguments: `{"path":"hello.txt"}`}),
		textRound("The file says hello."),
	)
	if err := os.WriteFile(filepath.Join(h.workspace, "hello.txt"), []byte("hello from the tool\n"), 0o600); err != nil {
		t.Fatalf("writing the workspace file: %v", err)
	}

	code, stdout, stderr := h.run(t, "--dir", h.workspace, "read hello.txt")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "The file says hello.") {
		t.Fatalf("stdout = %q, want the answer", stdout)
	}

	requests := h.script.requestsSeen()
	if len(requests) != 2 {
		t.Fatalf("the model saw %d requests, want 2", len(requests))
	}
	if len(requests[0].Tools) == 0 {
		t.Fatal("the first request carried no tool schemas; the model could not have asked for one")
	}
	// The second request is built from the transcript, which by then contains the tool result.
	var sawResult bool
	for _, message := range requests[1].Messages {
		if message.Role == provider.RoleTool && strings.Contains(message.Content, "hello from the tool") {
			sawResult = true
			if message.ToolCallID != "call_1" {
				t.Fatalf("the tool result carried ToolCallID %q, want call_1", message.ToolCallID)
			}
		}
	}
	if !sawResult {
		t.Fatalf("the second request carried no tool result with the file contents: %+v", requests[1].Messages)
	}

	// The same pairing holds in the log: the tool message answers call_1.
	for _, message := range h.logMessages(t, h.sessions(t)[0]) {
		if message.Role == provider.RoleTool && message.ToolCallID != "call_1" {
			t.Fatalf("the log's tool result carried ToolCallID %q, want call_1", message.ToolCallID)
		}
	}

	// The same turn has two rounds; their assistant messages are committed with distinct ids.
	assertDistinctIDs(t, h.logMessages(t, h.sessions(t)[0]))
}

// TestHeadlessRunContinuesAfterAToolFails is the failure half of the same loop: a tool that reports
// bad news does not end the turn — the turn ends when the model answers.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunContinuesAfterAToolFails(t *testing.T) {
	h := newHarness(t,
		toolCallRound(provider.ToolCall{ID: "call_1", Name: "read_file", Arguments: `{"path":"missing.txt"}`}),
		textRound("The file is missing."),
	)

	code, stdout, stderr := h.run(t, "--dir", h.workspace, "read missing.txt")

	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "The file is missing.") {
		t.Fatalf("stdout = %q, want the answer", stdout)
	}

	requests := h.script.requestsSeen()
	if len(requests) != 2 {
		t.Fatalf("the model saw %d requests, want 2", len(requests))
	}
	var sawFailure bool
	for _, message := range requests[1].Messages {
		if message.Role == provider.RoleTool && strings.Contains(message.Content, "missing.txt") {
			sawFailure = true
		}
	}
	if !sawFailure {
		t.Fatalf("the second request carried no tool result naming the missing file: %+v", requests[1].Messages)
	}
}

// TestHeadlessRunReportsAProviderError is the failure path of the turn: the model fails, the exit
// code is one, and the error reaches stderr.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunReportsAProviderError(t *testing.T) {
	h := newHarness(t, []provider.Chunk{
		provider.ErrorChunk{Err: errors.New("the vendor refused the request")},
	})

	code, stdout, stderr := h.run(t, "please fail")

	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, "the vendor refused the request") {
		t.Fatalf("stderr = %q, want the provider error", stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want it to be empty", stdout)
	}
}

// TestHeadlessRunRejectsAnEmptyTask: a command line with nothing to do is a usage error, not a
// failure.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunRejectsAnEmptyTask(t *testing.T) {
	h := newHarness(t)

	code, stdout, stderr := h.run(t)

	if code != 2 {
		t.Fatalf("exit code = %d, want 2; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, "nothing to do") {
		t.Fatalf("stderr = %q, want the nothing-to-do notice", stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want it to be empty", stdout)
	}
}

// TestHeadlessRunRefusesAnUnusableConfig: a configuration the assembly cannot obey is a run failure
// with the reason on stderr, not a panic.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunRefusesAnUnusableConfig(t *testing.T) {
	h := newHarness(t)
	body := `default_model = "e2e-not-a-kind"

[[providers]]
name = "e2e-not-a-kind"
kind = "e2e-not-a-kind"
base_url = "http://127.0.0.1:1/"
models = ["scripted-model"]
`
	if err := os.WriteFile(filepath.Join(h.home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	code, _, stderr := h.run(t, "hi")

	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, "e2e-not-a-kind") {
		t.Fatalf("stderr = %q, want the unknown kind named", stderr)
	}
}

// TestHeadlessRunRequiresAKeyForAnEntitledProvider: a provider that names an environment variable
// but has no such variable is a run failure that names the variable.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunRequiresAKeyForAnEntitledProvider(t *testing.T) {
	h := newHarness(t)
	body := fmt.Sprintf(`default_model = "%s"

[[providers]]
name = "%s"
kind = "e2e-fake"
base_url = "http://127.0.0.1:1/"
models = ["scripted-model"]
api_key_env = "PRX_E2E_MISSING_KEY"
`, h.name, h.name)
	if err := os.WriteFile(filepath.Join(h.home, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	code, _, stderr := h.run(t, "hi")

	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, "PRX_E2E_MISSING_KEY") {
		t.Fatalf("stderr = %q, want the missing variable named", stderr)
	}
}

// TestHeadlessRunContinuesASession is the resume half of the ticket: a second run with --continue
// picks up the session the first run wrote, and the model sees the earlier turns.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunContinuesASession(t *testing.T) {
	h := newHarness(t,
		textRound("first answer"),
		textRound("second answer"),
	)

	code, _, stderr := h.run(t, "first task")
	if code != 0 {
		t.Fatalf("first run exit code = %d, want 0; stderr = %s", code, stderr)
	}
	code, stdout, stderr := h.run(t, "--continue", "second task")
	if code != 0 {
		t.Fatalf("second run exit code = %d, want 0; stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "second answer") {
		t.Fatalf("stdout = %q, want the second answer", stdout)
	}

	requests := h.script.requestsSeen()
	if len(requests) != 2 {
		t.Fatalf("the model saw %d requests, want 2", len(requests))
	}
	// The second run's request is built from the resumed transcript, so it carries the first turn.
	var sawFirstTask, sawFirstAnswer bool
	for _, message := range requests[1].Messages {
		if message.Role == provider.RoleUser && message.Content == "first task" {
			sawFirstTask = true
		}
		if message.Role == provider.RoleAssistant && message.Content == "first answer" {
			sawFirstAnswer = true
		}
	}
	if !sawFirstTask || !sawFirstAnswer {
		t.Fatalf("the resumed request did not carry the first turn: %+v", requests[1].Messages)
	}

	sessions := h.sessions(t)
	if len(sessions) != 1 {
		t.Fatalf("sessions created = %v, want exactly one for --continue", sessions)
	}
	messages := h.logMessages(t, sessions[0])
	if got := assistantTexts(messages); len(got) != 2 || got[0] != "first answer" || got[1] != "second answer" {
		t.Fatalf("session log assistant messages = %v, want [first answer second answer]", got)
	}

	assertDistinctIDs(t, h.logMessages(t, sessions[0]))
}

// TestHeadlessRunCopiesASession: --copy forks a copy of the resumed session, leaving the original
// untouched.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunCopiesASession(t *testing.T) {
	h := newHarness(t,
		textRound("original answer"),
		textRound("copy answer"),
	)

	code, _, stderr := h.run(t, "original task")
	if code != 0 {
		t.Fatalf("first run exit code = %d, want 0; stderr = %s", code, stderr)
	}
	code, stdout, stderr := h.run(t, "--continue", "--copy", "copy task")
	if code != 0 {
		t.Fatalf("second run exit code = %d, want 0; stderr = %s", code, stderr)
	}
	if !strings.Contains(stdout, "copy answer") {
		t.Fatalf("stdout = %q, want the copy's answer", stdout)
	}

	sessions := h.sessions(t)
	if len(sessions) != 2 {
		t.Fatalf("sessions created = %v, want two for --copy", sessions)
	}
	// The original session keeps its first turn and never sees the copy's answer; the copy carries
	// both turns. Either session may be the original, so assert by content, not by order.
	var originalSeen, copiedSeen bool
	for _, id := range sessions {
		got := assistantTexts(h.logMessages(t, id))
		if slices.Equal(got, []string{"original answer"}) {
			originalSeen = true
			continue
		}
		if slices.Equal(got, []string{"original answer", "copy answer"}) {
			copiedSeen = true
			continue
		}
		t.Fatalf("unexpected session %s with assistant messages %v", id, got)
	}
	if !originalSeen {
		t.Fatalf("the original session was not found with exactly one assistant turn")
	}
	if !copiedSeen {
		t.Fatalf("the copied session was not found with both assistant turns")
	}
}

// TestHeadlessRunRefusesASessionInUse holds the session with a real run, not by hand-taking a
// kernel lock: the first run's model waits until the test lets it go, and while it waits, a
// --continue run against the same session is refused, naming this process's PID and pointing at
// --copy. The first run is then let finish: it must exit 0 with its answer in the log.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunRefusesASessionInUse(t *testing.T) {
	h := newHarness(t, textRound("first answer"))
	gate := make(chan struct{})
	entered := make(chan struct{})
	h.script.gate = gate
	h.script.entered = entered

	type outcome struct {
		code   int
		stdout string
		stderr string
	}
	done := make(chan outcome, 1)
	go func() {
		var stdout, stderr strings.Builder
		code := cli.Run([]string{"run", "first task"}, &stdout, &stderr)
		done <- outcome{code, stdout.String(), stderr.String()}
	}()

	// Wait for the first run to reach the model: only then is the lease held by a real turn.
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first run never reached the model")
	}

	code, stdout, stderr := h.run(t, "--continue", "second task")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1; stderr = %s", code, stderr)
	}
	if !strings.Contains(stderr, fmt.Sprintf("process %d", os.Getpid())) {
		t.Fatalf("stderr = %q, want it to name this process's PID %d", stderr, os.Getpid())
	}
	if !strings.Contains(stderr, "--copy") {
		t.Fatalf("stderr = %q, want it to point at --copy", stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want it to be empty", stdout)
	}

	// Let the first run finish and check it did.
	close(gate)
	var first outcome
	select {
	case first = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the first run never finished")
	}
	if first.code != 0 {
		t.Fatalf("first run exit code = %d, want 0; stderr = %s", first.code, first.stderr)
	}

	sessions := h.sessions(t)
	if len(sessions) != 1 {
		t.Fatalf("sessions created = %v, want exactly one", sessions)
	}
	messages := h.logMessages(t, sessions[0])
	if !strings.Contains(strings.Join(assistantTexts(messages), " "), "first answer") {
		t.Fatalf("session log = %v, want the first run's answer", messages)
	}
}

// TestHeadlessRunSendsTheSystemPrompt is E4-T15 through the real command path: the configured prompt, or
// the built-in one naming the workspace, is the first message the model sees. The unit tests cannot see
// whether assembly hands the configuration's prompt to the controller at all.
//
//nolint:paralleltest // process-global PRX_HOME, see above
func TestHeadlessRunSendsTheSystemPrompt(t *testing.T) {
	t.Run("the built-in prompt names the workspace", func(t *testing.T) {
		h := newHarness(t, textRound("ok"))
		if code, _, stderr := h.run(t, "--dir", h.workspace, "hello"); code != 0 {
			t.Fatalf("exit code = %d; stderr = %s", code, stderr)
		}
		first := h.script.requestsSeen()[0].Messages[0]
		if first.Role != provider.RoleSystem || !strings.Contains(first.Content, "Workspace root: "+h.workspace+"\n") {
			t.Errorf("the first message is a %s message:\n%s\nwant the built-in prompt naming %s", first.Role, first.Content, h.workspace)
		}
	})
	t.Run("a configured prompt file replaces it", func(t *testing.T) {
		h := newHarness(t, textRound("ok"))
		if err := os.WriteFile(filepath.Join(h.home, "prompt.md"), []byte("you are the configured prompt"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, h.home, h.name, "\n[agent]\nsystem_prompt_file = \"prompt.md\"\n")
		if code, _, stderr := h.run(t, "--dir", h.workspace, "hello"); code != 0 {
			t.Fatalf("exit code = %d; stderr = %s", code, stderr)
		}
		first := h.script.requestsSeen()[0].Messages[0]
		if first.Role != provider.RoleSystem || first.Content != "you are the configured prompt" {
			t.Errorf("the first message is a %s message %q, want the configured prompt", first.Role, first.Content)
		}
	})
}

// TestHeadlessRunCancelsOnASignal is E14-T8 for SIGINT and SIGTERM alike. The model is held at a gate; the signal
// must cancel the turn, and the run must exit 1, say it was interrupted, leave every message the turn committed in the
// log, and close the session.
//
//nolint:paralleltest // process-global PRX_HOME, and a signal goes to the whole process
func TestHeadlessRunCancelsOnASignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			h := newHarness(t, textRound("never sent"), textRound("carried on"))
			gate := make(chan struct{})
			entered := make(chan struct{})
			h.script.gate = gate
			h.script.entered = entered

			type outcome struct {
				code   int
				stderr string
			}
			done := make(chan outcome, 1)
			go func() {
				var stdout, stderr strings.Builder
				code := cli.Run([]string{"run", "--dir", h.workspace, "first task"}, &stdout, &stderr)
				done <- outcome{code, stderr.String()}
			}()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("the run never reached the model")
			}
			if err := syscall.Kill(syscall.Getpid(), sig); err != nil {
				t.Fatalf("sending %v: %v", sig, err)
			}
			var result outcome
			select {
			case result = <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("the run never exited after %v", sig)
			}
			if result.code != 1 {
				t.Fatalf("exit code = %d, want 1; stderr = %s", result.code, result.stderr)
			}
			if !strings.Contains(result.stderr, "interrupted") {
				t.Fatalf("stderr = %q, want the interruption named", result.stderr)
			}

			// Every message the turn committed is in the request the model was answering when the signal came,
			// after the system prompt; the log must hold the same ones, in the same order.
			sessions := h.sessions(t)
			if len(sessions) != 1 {
				t.Fatalf("sessions created = %v, want exactly one", sessions)
			}
			var logged []string
			for _, message := range h.logMessages(t, sessions[0]) {
				if !message.Hidden {
					logged = append(logged, string(message.Role)+": "+message.Content)
				}
			}
			request := h.script.requestsSeen()[0].Messages[1:]
			sent := make([]string, 0, len(request))
			for _, message := range request {
				sent = append(sent, string(message.Role)+": "+message.Content)
			}
			if !slices.Equal(logged, sent) {
				t.Fatalf("the log holds\n%q\nwant what the turn had committed\n%q", logged, sent)
			}

			// Closed: a session left open keeps its lease, and continuing it would be refused as in use.
			close(gate)
			code, _, stderr := h.run(t, "--dir", h.workspace, "--continue", "carry on")
			if code != 0 {
				t.Fatalf("continuing the interrupted session: exit code = %d, want 0; stderr = %s", code, stderr)
			}
			if got := h.sessions(t); len(got) != 1 {
				t.Fatalf("sessions after continuing = %v, want the same one", got)
			}
		})
	}
}

// stubbornRunEnv turns this test binary into the child of TestASecondSignalKillsTheRun.
const stubbornRunEnv = "E2E_STUBBORN_RUN"

// stubbornProvider never lets a turn end: it says when it is reached and when it is cancelled, and then ignores the
// cancellation, so only a second signal can end that run.
type stubbornProvider struct{ t *testing.T }

func (stubbornProvider) Name() string { return "stubborn" }

func (p stubbornProvider) Stream(ctx context.Context, _ provider.Request) (<-chan provider.Chunk, error) {
	// Logged rather than printed: the parent runs this with -test.v, which streams it.
	p.t.Log("entered")
	<-ctx.Done()
	p.t.Log("cancelled")
	// A timer rather than an empty select, which the runtime can report as a deadlock, and bounded so that a parent
	// that dies does not leave a process behind.
	<-time.After(time.Minute)
	return nil, ctx.Err()
}

// TestStubbornRunChild is not a test. Run with stubbornRunEnv set it is the prx run that TestASecondSignalKillsTheRun
// starts and signals, because a signal that kills a process cannot be observed from inside it.
func TestStubbornRunChild(t *testing.T) { //nolint:paralleltest // a helper process, and the only test running in it
	if os.Getenv(stubbornRunEnv) == "" {
		t.Skip("only meaningful as a helper process")
	}
	err := provider.Register("e2e-fake", func(provider.Config) (provider.Provider, error) { return stubbornProvider{t: t}, nil })
	if err != nil {
		t.Fatalf("registering the stubborn provider: %v", err)
	}
	code := cli.Run([]string{"run", "a task that will not stop"}, io.Discard, io.Discard)
	t.Fatalf("the run ended on its own with exit code %d; it should have been killed", code)
}

// TestASecondSignalKillsTheRun is E14-T8's second criterion. The first Ctrl-C asks the turn to stop; a turn that will
// not stop must not hold the person hostage, so the second Ctrl-C ends the process at once, killed by the signal.
func TestASecondSignalKillsTheRun(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeConfig(t, home, "stubborn", "")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.v", "-test.run=^TestStubbornRunChild$", "-test.count=1")
	child.Dir = t.TempDir()
	child.Env = append(os.Environ(), stubbornRunEnv+"=1", config.HomeEnvVar+"="+home)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if startErr := child.Start(); startErr != nil {
		t.Fatalf("starting the child run: %v", startErr)
	}
	t.Cleanup(func() { _ = child.Process.Kill() })

	lines := make(chan string)
	go func() {
		defer close(lines)
		for scanner := bufio.NewScanner(out); scanner.Scan(); {
			lines <- scanner.Text()
		}
	}()
	await := func(want string) {
		t.Helper()
		deadline := time.After(30 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("the child ended before saying %q", want)
				}
				if strings.HasSuffix(line, ": "+want) {
					return
				}
			case <-deadline:
				t.Fatalf("the child never said %q", want)
			}
		}
	}

	await("entered")
	if err := child.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	// The turn has seen the cancellation, so the first signal was handled and its handler stopped before the second.
	await("cancelled")
	if err := child.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	exited := make(chan struct{})
	go func() {
		for range lines {
		}
		_ = child.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the second SIGINT did not end the run")
	}
	status, ok := child.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Fatalf("the child ended with %v, want it killed by SIGINT", child.ProcessState)
	}
}
