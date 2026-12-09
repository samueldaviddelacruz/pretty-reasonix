// Package run is the headless frontend: one task in, one answer out, no terminal UI.
//
// It is a sink over the same events the TUI consumes, which is the property §6.4 exists for — a second
// frontend is a second renderer, not a second code path.
package run

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/assembly"
	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/contract/provider"
)

// Options is what the command line decided.
type Options struct {
	Task   string
	Dir    string
	Model  string
	Effort string
	Preset string
	// Print asks for the final answer and nothing else: no deltas, no tool rows, no informational notices.
	Print bool
	// PromptFile reads the task from a file, for a prompt too long to quote.
	PromptFile string
	// Continue resumes the newest session.
	Continue bool
	// Resume names a session: an id, a path, or a substring of its title.
	Resume string
	// Copy starts from a copy of the resumed session and leaves the original untouched.
	Copy bool
}

// Parse reads the arguments, accepting flags anywhere: before the verb, after it, or between the words of a
// task. A task is prose, so a person writing one should not have to remember where the flags go — and a parser
// that only accepted them first would swallow `--help` written inside a prompt.
//
// An argument that is not a flag is part of the task, joined with spaces, which is why a quoted task and a bare
// one behave identically.
func Parse(args []string) (Options, error) {
	var options Options
	var words []string

	for index := 0; index < len(args); index++ {
		arg := args[index]
		if !strings.HasPrefix(arg, "-") {
			words = append(words, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		next := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if index+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value", name)
			}
			index++
			return args[index], nil
		}
		var err error
		switch name {
		case "--dir", "-C":
			options.Dir, err = next()
		case "--model", "-m":
			options.Model, err = next()
		case "--effort":
			options.Effort, err = next()
		case "--preset":
			options.Preset, err = next()
		case "-p", "--print":
			// A flag with no value: what follows is the task.
			options.Print = true
		case "--prompt-file", "--file":
			options.PromptFile, err = next()
		case "--continue", "-c":
			options.Continue = true
		case "--resume":
			options.Resume, err = next()
		case "--copy":
			options.Copy = true
		default:
			return Options{}, fmt.Errorf("unknown flag %q", name)
		}
		if err != nil {
			return Options{}, err
		}
	}
	options.Task = strings.Join(words, " ")
	return options, nil
}

// Run executes one task and reports by exit code: zero for an answer, one for a failed turn, two for a command
// line that cannot be obeyed.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	options, err := Parse(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: %v\n", err)
		return 2
	}
	task := strings.TrimSpace(options.Task)
	if task == "" && options.PromptFile != "" {
		fromFile, readErr := os.ReadFile(options.PromptFile)
		if readErr != nil {
			_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: reading %s: %v\n", options.PromptFile, readErr)
			return 1
		}
		task = strings.TrimSpace(string(fromFile))
	}
	if task == "" {
		// stdin is the second way to say it, so a task can come from a pipe or a heredoc without quoting.
		piped, readErr := io.ReadAll(stdin)
		if readErr != nil {
			_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: reading the task: %v\n", readErr)
			return 1
		}
		task = strings.TrimSpace(string(piped))
	}
	if task == "" {
		_, _ = fmt.Fprintln(stderr, config.BinaryName+" run: nothing to do; give a task as arguments or on stdin")
		return 2
	}

	sink := &printer{stdout: stdout, stderr: stderr, quiet: options.Print}
	built, err := assembly.Build(assembly.Options{
		Root:     options.Dir,
		Model:    options.Model,
		Effort:   options.Effort,
		Preset:   options.Preset,
		Sink:     sink,
		Continue: options.Continue,
		Resume:   options.Resume,
		Copy:     options.Copy,
		// The process boundary is where the real clock is read; everything below takes one. Rule [#87] asks for
		// injection, and this is the injection point rather than an exception to it.
		Now: time.Now(), //nolint:forbidigo // the CLI is the boundary that reads the wall clock
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: %v\n", err)
		return 1
	}
	// A resume that had to set bytes aside says so, and so does a --continue that found nothing to continue: both are
	// cases where the person expected one thing and got another, and silence would look like the difference between
	// them did not exist.
	if notice := built.Recovered.Notice(); notice != "" {
		_, _ = fmt.Fprintln(stderr, config.BinaryName+" run: "+notice)
	}
	if options.Continue && !built.Resumed {
		_, _ = fmt.Fprintln(stderr, config.BinaryName+" run: nothing to continue; started a new session")
	}
	for _, warning := range built.Warnings {
		_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: %s: %s: %s\n", warning.Source, warning.Key, warning.Note)
	}

	// The first SIGINT/SIGTERM cancels the turn; the run waits for Done and closes the session, then exits 1.
	// Catching only the first signal means a second one falls back to the default disposition and the process dies
	// immediately, as the person expects from Ctrl-C. signal.Stop is called the moment the first signal is received,
	// before the cancel, so the window in which a second signal could be swallowed is as small as Go's signal
	// delivery allows.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer signal.Stop(sigCh)
	go func() {
		// Also ends with the run: signal.Stop does not close the channel, so a run that saw no signal would leave
		// this goroutine blocked for the life of the process, one per call when Run is called in-process.
		select {
		case <-sigCh:
			signal.Stop(sigCh)
			cancel()
		case <-ctx.Done():
		}
	}()

	// Deferred as well as explicit below: a turn that failed on the way in still opened a session, and leaving its
	// descriptors open leaks them and loses whatever had been written. The deferred Close and the explicit Close
	// below are both intentional: Close is idempotent, and the defer covers the path where the turn never reached
	// the explicit close.
	defer func() {
		if closeErr := built.Close(); closeErr != nil {
			_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: the session was not fully saved: %v\n", closeErr)
		}
	}()

	control, err := built.Controller.Run(ctx, agent.TurnInput{Text: task})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: %v\n", err)
		return 1
	}
	<-control.Done()

	// Closed after the turn, not before: the session is the record of the run, and a failure to finish writing it is
	// reported on stderr so that lost history is never silent. The answer has already been shown, so this does not
	// turn a finished run into a failed one — but it does set the exit code, because a script's next step after a lost
	// conversation is different from its next step after a clean one.
	if closeErr := built.Close(); closeErr != nil {
		_, _ = fmt.Fprintf(stderr, config.BinaryName+" run: the session was not fully saved: %v\n", closeErr)
		sink.failed = true
	}
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(stderr, config.BinaryName+" run: interrupted")
		return 1
	}
	if sink.failed {
		return 1
	}
	return 0
}

// printer is the frontend: it renders an answer and reports anything that went wrong.
//
// Deliberately small. Presentation — streaming deltas, a status line, a diff card — is E14-T2's ticket; this one
// exists so the command is real and the engine has a second consumer that is not a test.
type printer struct {
	stdout io.Writer
	stderr io.Writer
	failed bool
	// streamed records that a text delta is on stdout without a line ending yet.
	streamed bool
	// reasoningOpen records that a reasoning row is on stderr without a line ending yet.
	reasoningOpen bool
	// quiet is --print: the answer and nothing else, so the output can be piped somewhere that parses it.
	quiet bool
	// lastAssistant is the most recent assistant MessageCommitted, held for the answer.
	lastAssistant *provider.Message
}

// Emit renders one event.
//
// The rows are the TUI's without the screen control: deltas go out as they arrive, a tool says what it did on one
// line, and the answer is not reprinted when it is committed — a frontend that streamed a token and then printed
// the whole message again would say everything twice.
//
// stderr is reserved for what a person must act on. A notice at informational level is a row like any other, and
// putting it on the error stream would make `prx run > answer.txt` produce an empty file and a wall of noise.
//
// Under --print the answer is the only thing stdout receives, and it is written once, when the turn ends
// (event.TurnDone with StatusDone), built from the final MessageCommitted — never from the deltas.
func (p *printer) Emit(e event.Event) {
	switch typed := e.(type) {
	case event.TextDelta:
		if p.quiet {
			return
		}
		p.endReasoningRow()
		_, _ = fmt.Fprint(p.stdout, typed.Text)
		p.streamed = true
	case event.ReasoningDelta:
		if p.quiet {
			return
		}
		p.endRow()
		if !p.reasoningOpen {
			_, _ = fmt.Fprint(p.stderr, "[thinking] ")
			p.reasoningOpen = true
		}
		_, _ = fmt.Fprint(p.stderr, typed.Text)
	case event.ToolResult:
		if p.quiet {
			return
		}
		p.endRow()
		p.endReasoningRow()
		outcome := "ok"
		switch {
		case typed.Err != nil:
			outcome = "failed"
		case typed.Truncated:
			outcome = "truncated"
		}
		_, _ = fmt.Fprintf(p.stdout, "[tool] %s\n", outcome)
	case event.MessageCommitted:
		if typed.Message.Role != provider.RoleAssistant {
			return
		}
		msg := typed.Message
		p.lastAssistant = &msg
		if p.quiet {
			// The answer is held until the turn ends; it is never printed here.
			return
		}
		p.endReasoningRow()
		if p.streamed {
			// Already on screen, token by token.
			p.endRow()
			return
		}
		_, _ = fmt.Fprintln(p.stdout, typed.Message.Content)
	case event.Notice:
		if typed.Level == event.NoticeError {
			p.endRow()
			p.endReasoningRow()
			_, _ = fmt.Fprintf(p.stderr, "[%s] %s\n", typed.Code, typed.Text)
			p.failed = true
			return
		}
		if typed.Level == event.NoticeWarn {
			// A warning is something a person must act on — a session that stopped saving is the one that exists — so
			// it goes to stderr as it arrives, under --print too. It does not fail the turn: the answer is still good,
			// and whatever the warning costs is for the end of the run to judge.
			p.endRow()
			p.endReasoningRow()
			_, _ = fmt.Fprintf(p.stderr, "[%s] %s\n", typed.Code, typed.Text)
			return
		}
		if p.quiet {
			return
		}
		p.endRow()
		p.endReasoningRow()
		_, _ = fmt.Fprintf(p.stdout, "[%s] %s\n", typed.Code, typed.Text)
	case event.TurnDone:
		p.endRow()
		p.endReasoningRow()
		if typed.Status != event.StatusDone {
			p.failed = true
			return
		}
		if p.quiet {
			p.printFinalAnswer()
		}
	}
}

// printFinalAnswer writes the answer under --print: the Content of the last assistant MessageCommitted, once,
// when the turn ends well and the last commit was an answer (no tool calls, non-empty content).
func (p *printer) printFinalAnswer() {
	if p.lastAssistant == nil {
		return
	}
	if len(p.lastAssistant.ToolCalls) > 0 {
		return
	}
	if p.lastAssistant.Content == "" {
		return
	}
	_, _ = fmt.Fprintln(p.stdout, p.lastAssistant.Content)
}

// endRow finishes a streamed line if one is open, so no row runs into the next.
func (p *printer) endRow() {
	if p.streamed {
		_, _ = fmt.Fprintln(p.stdout)
		p.streamed = false
	}
}

// endReasoningRow finishes an open reasoning row, so it ends before anything is written to either stream.
func (p *printer) endReasoningRow() {
	if p.reasoningOpen {
		_, _ = fmt.Fprintln(p.stderr)
		p.reasoningOpen = false
	}
}
