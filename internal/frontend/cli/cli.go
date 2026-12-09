// Package cli routes a command line to a frontend and owns the process exit
// code.
//
// It is one of only two places allowed to write to the process streams and
// decide an exit status (docs/TECHNICAL_DESIGN.md §6.2). It takes its writers
// as arguments rather than reaching for os.Stdout, so the whole surface is
// testable in memory (rule [#46]).
//
// Routing here is deliberately minimal: E19-T1 owns the full subcommand
// surface, and E10-T1 owns starting the terminal UI on a bare invocation. This
// ticket only needs the binary to run and report its version.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/charmbracelet/x/term"

	"pretty-reasonix/internal/agent"
	"pretty-reasonix/internal/assembly"
	"pretty-reasonix/internal/config"
	"pretty-reasonix/internal/contract/event"
	"pretty-reasonix/internal/frontend/run"
	"pretty-reasonix/internal/frontend/tui"
	"pretty-reasonix/internal/version"
)

// Exit codes are defined in docs/TECHNICAL_DESIGN.md §6.13: 0 finished, 1 run
// failure, 2 usage error, 3 unverified, 4 untrusted.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// usageLines is the short help shown for a bare invocation, for `help`, and
// after an unrecognised command.
//
// The command name comes from the identity constant rather than a literal: a
// usage line is an owner of that string like any other, and E1-T8 asserts there
// is only one (internal/architecture/identity_test.go).
var usageLines = []string{
	"",
	"Usage:",
	fmt.Sprintf("  %-18s start an interactive session", config.BinaryName),
	fmt.Sprintf("  %-18s run a task without a terminal UI", config.BinaryName+` run "task"`),
	fmt.Sprintf("  %-18s print build information", config.BinaryName+" version"),
	"",
	"Further subcommands (setup, doctor, mcp, trust, hooks, config) are tracked by",
	"Epic E19. See docs/TECHNICAL_DESIGN.md for the design of record.",
}

// binaryVersion is the one-line version report with the program's own name in
// front of it. internal/version reports build facts and deliberately does not
// know what the binary is called (E1-T8).
func binaryVersion() string {
	return config.BinaryName + " " + version.String()
}

// Run executes the command line and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return startSession(stdout, stderr)
	}

	// The headless frontend writes as it goes, so it cannot go through the buffered path below: an answer
	// composed into a []string would arrive after the turn ended, which is the opposite of streaming.
	if args[0] == "run" {
		return run.Run(args[1:], os.Stdin, stdout, stderr)
	}
	// A print flag before the verb reroutes to run --print, because `prx -p "task"` is how every other CLI in
	// this shape is written and refusing it would be a difference nobody can see the reason for.
	if args[0] == "-p" || args[0] == "--print" {
		return run.Run(args, os.Stdin, stdout, stderr)
	}

	switch args[0] {
	case "version", "--version", "-v":
		return emit(stdout, []string{binaryVersion()}, exitOK)
	case "help", "--help", "-h":
		return emit(stdout, usageLines, exitOK)
	default:
		first := fmt.Sprintf("%s: unknown command %q", config.BinaryName, args[0])
		return emit(stderr, append([]string{first}, usageLines...), exitUsage)
	}
}

// emit writes the lines and returns code, downgrading to a failure if the write
// itself failed: output we could not produce must not be reported as success
// (rules [#53] and [#54]).
func emit(w io.Writer, lines []string, code int) int {
	if err := writeLines(w, lines); err != nil {
		return exitFailure
	}
	return code
}

// writeLines writes one line at a time and returns the first failure instead of
// discarding it.
func writeLines(w io.Writer, lines []string) error {
	for _, line := range lines {
		if _, err := fmt.Fprintln(w, line); err != nil {
			return fmt.Errorf("writing output: %w", err)
		}
	}
	return nil
}

// startSession opens the terminal program when there is a terminal to open it on.
//
// The usage text has promised "start an interactive session" since the first ticket, and until now it printed the
// promise instead. The condition is deliberate: a program that draws escape sequences into a pipe has produced a file
// nobody can read, so anything that is not a character device gets the usage text it always got.
//
// The result is named because the deferred close can fail after the program has exited cleanly, and a session that did
// not save must not report success. Only a named result can be changed by a defer: this used to be a local variable,
// and `return exitCode` copied it out before the close ran, so a failed save still exited 0.
//
//nolint:nonamedreturns // the one case [#43] allows: a defer must be able to change what is returned
func startSession(stdout, stderr io.Writer) (exitCode int) {
	exitCode = exitOK

	// Both streams, because a program needs both: terminal output with piped input is a UI that can never receive a
	// key, and it would fail as a hang rather than as a message.
	if !bothAreTerminals(stdout, os.Stdin) {
		return emit(stdout, append([]string{binaryVersion()}, usageLines...), exitOK)
	}

	// Ctrl-C is handed to the program rather than intercepted: Bubble Tea installs its own handler, turns the signal
	// into an interrupt, quits cleanly and restores the terminal. A second handler here would race it, and the loser
	// would decide the exit code.
	// One builder, the same one the headless runner uses: a tool registered for one is available to the other, which is
	// the whole reason assembly exists rather than the two frontends each wiring their own.
	sink := event.NewChannelSink()
	now := time.Now() //nolint:forbidigo // the CLI is the boundary that reads the wall clock
	built, buildErr := assembly.Build(assembly.Options{Sink: sink, Now: now})
	if buildErr != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", config.BinaryName, buildErr)
		return exitFailure
	}
	// The turn's context outlives one keypress: it is cancelled when the program exits, so leaving mid-turn stops the
	// request and records the interruption rather than abandoning a goroutine.
	turnCtx, stopTurns := context.WithCancel(context.Background())
	var running agent.TurnControl

	// One defer, so the order is written out rather than implied by where two defers happen to sit: they unwind
	// last-in-first-out, and the pair this replaced closed the session first and lost what the turn wrote on its way out.
	defer func() {
		if closeErr := endSession(stopTurns, running, built.Close); closeErr != nil {
			_, _ = fmt.Fprintf(stderr, "%s: the session was not fully saved: %v\n", config.BinaryName, closeErr)
			exitCode = exitFailure
		}
	}()

	err := tui.Run(context.Background(), sessionOptions(turnCtx, built.Controller, &running, os.Stdin, stdout, sink))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", config.BinaryName, err)
		return exitFailure
	}
	return exitCode
}

// bothAreTerminals reports whether output and input are each a terminal.
//
// A real isatty, not os.ModeCharDevice: /dev/null is a character device, so a mode check would send `prx > /dev/null`
// — the ordinary way to silence a program, and the shape CI uses — into a terminal program with no terminal, where it
// hangs forever rather than exiting. Checking both is the same argument one stream further: terminal output with piped
// input is a UI that can never receive a key.
func bothAreTerminals(stdout io.Writer, stdin *os.File) bool {
	file, isFile := stdout.(*os.File)
	if !isFile {
		return false
	}
	outFd, outErr := fileDescriptor(file)
	inFd, inErr := fileDescriptor(stdin)
	if outErr != nil || inErr != nil {
		return false
	}
	return term.IsTerminal(outFd) && term.IsTerminal(inFd)
}

// fileDescriptor asks a file for its descriptor, which is what an isatty needs.
func fileDescriptor(file *os.File) (uintptr, error) {
	if file == nil {
		return 0, errors.New("no file")
	}
	return file.Fd(), nil
}

// sessionOptions is everything the program is handed, built where a test can reach it: the send/cancel pair is the
// only path from a key to the turn, so a field left out here is a key that silently does nothing.
//
// A submitted message starts the turn, and the turn's events reach the program through the sink the builder was given:
// the frontend never sees the controller and the controller never sees a terminal.
func sessionOptions(
	turnCtx context.Context,
	controller turnStarter,
	running *agent.TurnControl,
	in io.Reader,
	out io.Writer,
	sink *event.ChannelSink,
) tui.Options {
	send, cancel := turnWiring(turnCtx, controller, running)
	return tui.Options{
		In:     in,
		Out:    out,
		Sink:   sink,
		Send:   send,
		Cancel: cancel,
		Now:    time.Now, //nolint:forbidigo // the CLI is the boundary that reads the wall clock
	}
}

// turnStarter is the slice of the controller the TUI's wiring needs, so a test can drive the pair without a real one.
type turnStarter interface {
	Run(ctx context.Context, input agent.TurnInput) (agent.TurnControl, error)
}

// turnWiring returns the send/cancel pair the TUI drives. Send starts the turn and remembers it; cancel asks the
// live turn to stop. A cancelled turn leaves a recovery record for the next one; the CLI's deferred endSession still
// waits for the turn to finish writing before closing the session.
func turnWiring(turnCtx context.Context, controller turnStarter, running *agent.TurnControl) (func(string) error, func()) {
	send := func(text string) error {
		control, runErr := controller.Run(turnCtx, agent.TurnInput{Text: text})
		if runErr != nil {
			return runErr
		}
		*running = control
		return nil
	}
	cancel := func() {
		if *running != nil {
			(*running).Cancel()
		}
	}
	return send, cancel
}

// endSession stops the running turn, waits until it has finished writing, and only then closes the session.
//
// The order is the point. A cancelled turn is not a stopped one: the turn's goroutine still appends on its way out (the
// results of the tools it was running when the person quit), and the transcript is not safe to close while it does. A
// session closed first loses those messages without a word, because the append fails after Close has already returned.
//
// running is nil when nothing was ever sent, and that is the commonest exit.
func endSession(stopTurns context.CancelFunc, running agent.TurnControl, closeSession func() error) error {
	stopTurns()
	if running != nil {
		<-running.Done()
	}
	return closeSession()
}
