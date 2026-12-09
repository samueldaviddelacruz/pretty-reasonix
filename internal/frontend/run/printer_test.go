// The printer is unexported and its rows are the unit under test. Testing it through Run would need a
// configured provider and a real turn, which is a different test at a different level.
//
//nolint:testpackage // white-box on purpose: the rows are the subject
package run

import (
	"bytes"
	"strings"
	"testing"

	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
)

// render feeds events to a printer and returns what each stream received.
func render(events ...event.Event) (string, string, bool) {
	var stdout, stderr bytes.Buffer
	p := &printer{stdout: &stdout, stderr: &stderr}
	for _, e := range events {
		p.Emit(e)
	}
	return stdout.String(), stderr.String(), p.failed
}

// TestDeltasAreWrittenAsTheyArrive is E14-T2's first clause. The sequence matters: three deltas must produce one
// line, not three.
func TestDeltasAreWrittenAsTheyArrive(t *testing.T) {
	t.Parallel()
	stdout, stderr, failed := render(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "the module "},
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "is "},
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "pretty-reasonix"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "the module is pretty-reasonix\n" {
		t.Errorf("stdout is %q, want the deltas joined on one line", stdout)
	}
	if stderr != "" {
		t.Errorf("a clean run wrote %q to stderr", stderr)
	}
	if failed {
		t.Error("a clean run reported failure")
	}
}

// TestTheCommittedAnswerIsNotRepeated: a frontend that streamed a token and then printed the whole message would
// say everything twice.
func TestTheCommittedAnswerIsNotRepeated(t *testing.T) {
	t.Parallel()
	stdout, _, _ := render(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "answer"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role: provider.RoleAssistant, Content: "answer",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if strings.Count(stdout, "answer") != 1 {
		t.Errorf("the answer appears %d times:\n%s", strings.Count(stdout, "answer"), stdout)
	}
}

// TestAnUnstreamedAnswerIsStillPrinted, which is what happens for a turn whose text arrived in one chunk.
func TestAnUnstreamedAnswerIsStillPrinted(t *testing.T) {
	t.Parallel()
	stdout, _, _ := render(
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role: provider.RoleAssistant, Content: "a whole answer",
		}},
	)
	if !strings.Contains(stdout, "a whole answer") {
		t.Errorf("stdout is %q, want the answer", stdout)
	}
}

// TestInformationalNoticesGoToStdout is the second clause: stderr is for what a person must act on, and an
// informational notice on the error stream makes `prx run > answer.txt` produce an empty file.
func TestInformationalNoticesGoToStdout(t *testing.T) {
	t.Parallel()
	stdout, stderr, failed := render(
		event.Notice{Level: event.NoticeInfo, Code: "turn.recovered", Text: "turn-0001"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if strings.Contains(stderr, "turn.recovered") {
		t.Errorf("an informational notice went to stderr: %q", stderr)
	}
	if !strings.Contains(stdout, "turn.recovered") {
		t.Errorf("stdout is %q, want the notice as a row", stdout)
	}
	if failed {
		t.Error("an informational notice was treated as a failure")
	}
}

// TestAWarningGoesToStderrAndFailsTheTurn: the notices a person must act on are the ones that belong there.
func TestAWarningGoesToStderrAndFailsTheTurn(t *testing.T) {
	t.Parallel()
	stdout, stderr, failed := render(
		event.Notice{Level: event.NoticeError, Code: "turn.failed", Text: "the vendor said no"},
	)
	if !strings.Contains(stderr, "the vendor said no") {
		t.Errorf("stderr is %q, want the error", stderr)
	}
	if strings.Contains(stdout, "the vendor said no") {
		t.Errorf("an error was printed as a row on stdout: %q", stdout)
	}
	if !failed {
		t.Error("an error notice did not fail the run")
	}
}

// TestAToolRowDoesNotRunIntoTheAnswer: a streamed line has no ending yet, so a row printed after it must start
// fresh rather than continue the sentence.
func TestAToolRowDoesNotRunIntoTheAnswer(t *testing.T) {
	t.Parallel()
	stdout, _, _ := render(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "let me look"},
		event.ToolResult{CallID: "c1", Output: "module pretty-reasonix"},
		event.TextDelta{TurnID: "t", ItemID: "j", Text: "done"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	want := "let me look\n[tool] ok\ndone\n"
	if stdout != want {
		t.Errorf("stdout is %q, want %q", stdout, want)
	}
}

// TestPrintModeGivesTheAnswerAndNothingElse is E14-T3's criterion: deltas, tool rows and informational notices are
// all suppressed, so the output can be piped somewhere that parses it.
func TestPrintModeGivesTheAnswerAndNothingElse(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	p := &printer{stdout: &stdout, stderr: &stderr, quiet: true}
	for _, e := range []event.Event{
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "thinking out loud"},
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.ToolResult{CallID: "c1", Output: "module pretty-reasonix"},
		event.Notice{Level: event.NoticeInfo, Code: "turn.recovered", Text: "turn-0001"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role: provider.RoleAssistant, Content: "the answer",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	} {
		p.Emit(e)
	}

	if stdout.String() != "the answer\n" {
		t.Errorf("stdout is %q, want only the answer", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("a clean print run wrote %q to stderr", stderr.String())
	}
}

// TestALostSessionIsReportedOnStderrWhenItHappens is E9-T13's headless clause: a session that stopped saving is something
// a person must act on, so it goes to stderr as it arrives — even under --print, whose stdout is only the answer — and
// it does not fail the turn, whose answer is still good. The exit code is Close's to set, once the run is over.
func TestALostSessionIsReportedOnStderrWhenItHappens(t *testing.T) {
	t.Parallel()
	for _, quiet := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		p := &printer{stdout: &stdout, stderr: &stderr, quiet: quiet}
		p.Emit(event.Notice{Level: event.NoticeWarn, Code: event.CodeSessionWriteFailed, Text: "disk full"})

		if !strings.Contains(stderr.String(), event.CodeSessionWriteFailed) || !strings.Contains(stderr.String(), "disk full") {
			t.Errorf("quiet=%v: stderr is %q, want the notice", quiet, stderr.String())
		}
		if strings.Contains(stdout.String(), "disk full") {
			t.Errorf("quiet=%v: the warning was printed on stdout too: %q", quiet, stdout.String())
		}
		if p.failed {
			t.Errorf("quiet=%v: a warning failed the turn", quiet)
		}
	}
}

// renderQuiet feeds events to a quiet printer and returns what each stream received.
func renderQuiet(events ...event.Event) (string, string, bool) {
	var stdout, stderr bytes.Buffer
	p := &printer{stdout: &stdout, stderr: &stderr, quiet: true}
	for _, e := range events {
		p.Emit(e)
	}
	return stdout.String(), stderr.String(), p.failed
}

// twoRoundTurn is the two-round turn from the ticket: a tool round then a final answer.
func twoRoundTurn(status event.TurnStatus) []event.Event {
	return []event.Event{
		event.TurnStarted{TurnID: "t", Input: "read hello.txt"},
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "r1"},
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "let me look"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:      provider.RoleAssistant,
			Content:   "let me look",
			ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{"path":"hello.txt"}`}},
		}},
		event.UsageReported{TurnID: "t", Usage: provider.Usage{InputTokens: 11, OutputTokens: 3}},
		event.ToolDispatched{TurnID: "t", ItemID: "i", CallID: "call_1", Name: "read_file"},
		event.ToolResult{CallID: "call_1", Output: "hello from the tool"},
		event.ReasoningDelta{TurnID: "t", ItemID: "j", Text: "r2"},
		event.TextDelta{TurnID: "t", ItemID: "j", Text: "the answer"},
		event.MessageCommitted{TurnID: "t", ItemID: "j", Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: "the answer",
		}},
		event.UsageReported{TurnID: "t", Usage: provider.Usage{InputTokens: 11, OutputTokens: 3}},
		event.TurnDone{TurnID: "t", Status: status},
	}
}

// TestPrintModePrintsOnlyTheFinalAnswer is R1: under -p, stdout is exactly the final answer, once.
func TestPrintModePrintsOnlyTheFinalAnswer(t *testing.T) {
	t.Parallel()
	stdout, stderr, _ := renderQuiet(twoRoundTurn(event.StatusDone)...)
	if stdout != "the answer\n" {
		t.Errorf("stdout is %q, want exactly the final answer", stdout)
	}
	if strings.Contains(stderr, "r1") || strings.Contains(stderr, "r2") {
		t.Errorf("stderr holds reasoning: %q", stderr)
	}
}

// TestDefaultModeRendersBothRounds is R7: default mode keeps the streamed rows and prints the tool row.
func TestDefaultModeRendersBothRounds(t *testing.T) {
	t.Parallel()
	stdout, stderr, _ := render(twoRoundTurn(event.StatusDone)...)
	if stdout != "let me look\n[tool] ok\nthe answer\n" {
		t.Errorf("stdout is %q", stdout)
	}
	if stderr != "[thinking] r1\n[thinking] r2\n" {
		t.Errorf("stderr is %q, want one [thinking] row per round", stderr)
	}
}

// TestPrintModePrintsNothingUntilTurnDone is R2: stdout stays empty after every event up to and including the
// last MessageCommitted; only TurnDone writes the answer.
func TestPrintModePrintsNothingUntilTurnDone(t *testing.T) {
	t.Parallel()
	events := twoRoundTurn(event.StatusDone)
	var stdout, stderr bytes.Buffer
	p := &printer{stdout: &stdout, stderr: &stderr, quiet: true}
	for i, e := range events {
		p.Emit(e)
		if _, ok := e.(event.TurnDone); !ok && stdout.String() != "" {
			t.Fatalf("event %d (%T) wrote stdout %q", i, e, stdout.String())
		}
	}
	if stdout.String() != "the answer\n" {
		t.Errorf("stdout is %q, want the answer after TurnDone", stdout.String())
	}
}

// TestPrintModeStaysEmptyOnFailedOrBlockedTurn is R2: any other TurnDone status keeps stdout empty.
func TestPrintModeStaysEmptyOnFailedOrBlockedTurn(t *testing.T) {
	t.Parallel()
	for _, status := range []event.TurnStatus{event.StatusFailed, event.StatusBlocked} {
		stdout, _, _ := renderQuiet(twoRoundTurn(status)...)
		if stdout != "" {
			t.Errorf("status %v: stdout is %q, want empty", status, stdout)
		}
	}
}

// TestPrintModePrintsAnswerOnce is R4: the answer comes from the commit, so it prints exactly once whether or
// not deltas were streamed.
func TestPrintModePrintsAnswerOnce(t *testing.T) {
	t.Parallel()
	// No TextDelta events at all: the answer must still print.
	stdout, _, _ := renderQuiet(
		event.TurnStarted{TurnID: "t", Input: "x"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: "answer from commit",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "answer from commit\n" {
		t.Errorf("stdout is %q, want the commit's content once", stdout)
	}
	// With deltas: still exactly once.
	stdout, _, _ = renderQuiet(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "answer"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: "answer",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "answer\n" {
		t.Errorf("stdout is %q, want exactly one answer", stdout)
	}
}

// TestPrintModeStaysEmptyWhenLastCommitAsksForTools is R3: a last commit with ToolCalls is not an answer.
func TestPrintModeStaysEmptyWhenLastCommitAsksForTools(t *testing.T) {
	t.Parallel()
	stdout, _, _ := renderQuiet(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "let me look"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:      provider.RoleAssistant,
			Content:   "let me look",
			ToolCalls: []provider.ToolCall{{ID: "call_1", Name: "read_file", Arguments: `{}`}},
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "" {
		t.Errorf("stdout is %q, want empty", stdout)
	}
}

// TestReasoningRowsEndAcrossStreams is R8: reasoning immediately followed by text ends the stderr row first;
// the text's stdout row ends before the next reasoning row starts.
func TestReasoningRowsEndAcrossStreams(t *testing.T) {
	t.Parallel()
	stdout, stderr, _ := render(
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "hello"},
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "more"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stderr != "[thinking] hmm\n[thinking] more\n" {
		t.Errorf("stderr is %q", stderr)
	}
	if stdout != "hello\n" {
		t.Errorf("stdout is %q", stdout)
	}
}

// sharedWriter is an io.Writer that appends to one buffer, used to prove that rows on the two streams
// never run into each other.
type sharedWriter struct{ buf *bytes.Buffer }

func (w *sharedWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

// renderShared feeds events to a printer whose stdout and stderr are the same writer, so a missing
// newline anywhere shows up as two rows glued together.
func renderShared(events ...event.Event) string {
	var buf bytes.Buffer
	w := &sharedWriter{buf: &buf}
	p := &printer{stdout: w, stderr: w}
	for _, e := range events {
		p.Emit(e)
	}
	return buf.String()
}

// TestReasoningDeltaEndsAnOpenTextRow is R8: a text row still open must be ended before the next
// [thinking] row starts.
func TestReasoningDeltaEndsAnOpenTextRow(t *testing.T) {
	t.Parallel()
	got := renderShared(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "hello"},
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	want := "hello\n[thinking] hmm\n"
	if got != want {
		t.Errorf("combined output is %q, want %q", got, want)
	}
}

// TestEmptyAnswerPrintsNothing is R3: an answer whose Content is empty prints nothing, not a lone \n.
func TestEmptyAnswerPrintsNothing(t *testing.T) {
	t.Parallel()
	stdout, _, _ := renderQuiet(
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: "",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "" {
		t.Errorf("stdout is %q, want empty", stdout)
	}
}

// TestToolResultEndsAnOpenReasoningRow is R8: a tool row must start on a fresh line after a reasoning row.
func TestToolResultEndsAnOpenReasoningRow(t *testing.T) {
	t.Parallel()
	got := renderShared(
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.ToolResult{CallID: "c1", Output: "out"},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	want := "[thinking] hmm\n[tool] ok\n"
	if got != want {
		t.Errorf("combined output is %q, want %q", got, want)
	}
}

// TestErrorNoticeEndsOpenRows is R8: an error notice ends an open text row and an open reasoning row
// before its stderr line.
func TestErrorNoticeEndsOpenRows(t *testing.T) {
	t.Parallel()
	got := renderShared(
		event.TextDelta{TurnID: "t", ItemID: "i", Text: "hi"},
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.Notice{Level: event.NoticeError, Code: "turn.failed", Text: "the vendor said no"},
		event.TurnDone{TurnID: "t", Status: event.StatusFailed},
	)
	want := "hi\n[thinking] hmm\n[turn.failed] the vendor said no\n"
	if got != want {
		t.Errorf("combined output is %q, want %q", got, want)
	}
}

// TestUnstreamedCommitEndsAnOpenReasoningRow is R8: an answer that arrived in one commit (no deltas)
// must start on a fresh line after a reasoning row.
func TestUnstreamedCommitEndsAnOpenReasoningRow(t *testing.T) {
	t.Parallel()
	got := renderShared(
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "hmm"},
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role:    provider.RoleAssistant,
			Content: "the answer",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	want := "[thinking] hmm\nthe answer\n"
	if got != want {
		t.Errorf("combined output is %q, want %q", got, want)
	}
}

// TestAWarningEndsAnOpenReasoningRow is R8 for the one notice that reaches stderr without failing the turn: a
// warning arriving mid-thought must start its own line rather than continue the reasoning row.
func TestAWarningEndsAnOpenReasoningRow(t *testing.T) {
	t.Parallel()
	got := renderShared(
		event.ReasoningDelta{TurnID: "t", ItemID: "i", Text: "thinking"},
		event.Notice{Level: event.NoticeWarn, Code: event.CodeSessionWriteFailed, Text: "disk full"},
	)
	if want := "[thinking] thinking\n[" + event.CodeSessionWriteFailed + "] disk full\n"; got != want {
		t.Errorf("the two streams together read %q, want %q", got, want)
	}
}

// TestPrintModeAnswersOnlyFromTheAssistant: -p holds the last assistant commit as the answer, so a commit in
// another role arriving after it must not take its place.
func TestPrintModeAnswersOnlyFromTheAssistant(t *testing.T) {
	t.Parallel()
	stdout, _, _ := renderQuiet(
		event.MessageCommitted{TurnID: "t", ItemID: "i", Message: provider.Message{
			Role: provider.RoleAssistant, Content: "the answer",
		}},
		event.MessageCommitted{TurnID: "t", ItemID: "j", Message: provider.Message{
			Role: provider.RoleUser, Content: "not an answer",
		}},
		event.TurnDone{TurnID: "t", Status: event.StatusDone},
	)
	if stdout != "the answer\n" {
		t.Errorf("stdout is %q, want only the assistant's answer", stdout)
	}
}
