package session_test

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"pretty-reasonix/internal/contract/provider"
	"pretty-reasonix/internal/session"
)

// holdEnv names the session a helper process opens. The helper is this test binary run again: what a lease promises is
// about processes, and two handles in one process would not show that the kernel lets go when one dies.
const holdEnv = "SESSION_LEASE_HOLD"

// TestLeaseHelperProcess is not a test. Run with holdEnv set it opens that session, says so and waits to be killed.
func TestLeaseHelperProcess(t *testing.T) { //nolint:paralleltest // a helper process, and the only test running in it
	dir := os.Getenv(holdEnv)
	if dir == "" {
		t.Skip("only meaningful as a helper process")
	}
	transcript, _, err := session.LoadPersistent(session.NewLayout(dir, "sess"))
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	// Logged rather than printed: the parent runs this with -test.v, which streams it.
	t.Log("holding")
	// A timer rather than an empty select, which the runtime reports as a deadlock, and bounded so that a parent that
	// dies does not leave a process behind.
	<-time.After(time.Minute)
	runtime.KeepAlive(transcript)
}

// holder starts a process that holds the session, and returns it once it does.
func holder(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.v", "-test.run=^TestLeaseHelperProcess$")
	cmd.Env = append(os.Environ(), holdEnv+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if startErr := cmd.Start(); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if strings.Contains(lines.Text(), "holding") {
			return cmd
		}
	}
	t.Fatal("the helper process never held the session")
	return nil
}

// closedSession writes a closed session with one message and returns where it is.
func closedSession(t *testing.T) (string, session.Layout) {
	t.Helper()
	dir := t.TempDir()
	layout := session.NewLayout(dir, "sess")
	transcript, err := session.NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	transcript.Append(session.Message{ID: "m1", Role: provider.RoleUser, Content: "hello"})
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	return dir, layout
}

// tear leaves a half-written record at the end of the log, which is what another process's write looks like mid-way.
func tear(t *testing.T, layout session.Layout) []byte {
	t.Helper()
	body, err := os.ReadFile(layout.Events)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	body = append(body, []byte(`{"schema_version":1,"type":"app`)...)
	if writeErr := os.WriteFile(layout.Events, body, session.ModeTranscript); writeErr != nil {
		t.Fatalf("WriteFile: %v", writeErr)
	}
	return body
}

// TestASecondWriterIsRefusedBeforeItWritesAnything is E9-T7. Another process holds the session and is half way through a
// record. Opening it must refuse, name the holder, offer --copy, and leave every file as it was: salvage would read that
// half record as damage and cut it off.
func TestASecondWriterIsRefusedBeforeItWritesAnything(t *testing.T) {
	t.Parallel()
	dir, layout := closedSession(t)
	first := holder(t, dir)
	log := tear(t, layout)

	_, _, err := session.LoadPersistent(layout)
	if !errors.Is(err, session.ErrSessionInUse) {
		t.Fatalf("R1 violated: a second writer got %v, want ErrSessionInUse", err)
	}
	inUse, ok := errors.AsType[*session.InUseError](err)
	if !ok {
		t.Fatalf("R1 violated: the error is %T, want *InUseError", err)
	}
	if inUse.ID != "sess" || inUse.Holder.PID != first.Process.Pid {
		t.Errorf("R1 violated: the error names %q held by %d, want sess held by %d", inUse.ID, inUse.Holder.PID, first.Process.Pid)
	}
	for _, want := range []string{"sess", strconv.Itoa(first.Process.Pid), "--copy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("R1 violated: the message %q does not mention %s", err, want)
		}
	}
	after, readErr := os.ReadFile(layout.Events)
	if readErr != nil || string(after) != string(log) {
		t.Errorf("R2 violated: the refused writer changed the log (%v)", readErr)
	}
	if _, statErr := os.Stat(layout.Events + ".damaged"); statErr == nil {
		t.Error("R2 violated: the refused writer salvaged the holder's log")
	}
}

// TestADeadHoldersLeaseIsReclaimedWithANotice: a process that was killed never closed its session. The next one opens it
// and says whose it was.
func TestADeadHoldersLeaseIsReclaimedWithANotice(t *testing.T) {
	t.Parallel()
	dir, layout := closedSession(t)
	dead := holder(t, dir)
	if err := dead.Process.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	_ = dead.Wait()

	transcript, recovered, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("R3 violated: a dead process still holds the session: %v", err)
	}
	if recovered.Reclaimed == nil || recovered.Reclaimed.PID != dead.Process.Pid {
		t.Fatalf("R3 violated: Reclaimed is %+v, want process %d", recovered.Reclaimed, dead.Process.Pid)
	}
	if !strings.Contains(recovered.Notice(), strconv.Itoa(dead.Process.Pid)) {
		t.Errorf("R3 violated: the notice %q does not name process %d", recovered.Notice(), dead.Process.Pid)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

// TestACleanCloseLeavesNothingToReclaim: the notice is for a session that was not closed, so an ordinary resume has none.
func TestACleanCloseLeavesNothingToReclaim(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	for range 2 {
		transcript, recovered, err := session.LoadPersistent(layout)
		if err != nil {
			t.Fatalf("R4 violated: a closed session could not be opened: %v", err)
		}
		if recovered.Reclaimed != nil || recovered.Notice() != "" {
			t.Errorf("R4 violated: reclaimed %+v, notice %q after a clean close", recovered.Reclaimed, recovered.Notice())
		}
		if closeErr := transcript.Close(); closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}
	}
}

// TestANewSessionIsHeldToo: opening for writing takes the lease however it was opened.
func TestANewSessionIsHeldToo(t *testing.T) {
	t.Parallel()
	layout := session.NewLayout(t.TempDir(), "sess")
	transcript, err := session.NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	if _, _, loadErr := session.LoadPersistent(layout); !errors.Is(loadErr, session.ErrSessionInUse) {
		t.Errorf("R1 violated: a session being written was opened again: %v", loadErr)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

// TestAFailedOpenHoldsNothing: an open that fails after taking the lease gives it back, or the session could not be opened
// again until the process ended.
func TestAFailedOpenHoldsNothing(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	sound, err := os.ReadFile(layout.Events)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if writeErr := os.WriteFile(layout.Events, []byte(`{"schema_version":99,"type":"append"}`+"\n"), session.ModeTranscript); writeErr != nil {
		t.Fatalf("WriteFile: %v", writeErr)
	}
	if _, _, loadErr := session.LoadPersistent(layout); !errors.Is(loadErr, session.ErrNewerLog) {
		t.Fatalf("LoadPersistent: %v, want ErrNewerLog", loadErr)
	}
	if writeErr := os.WriteFile(layout.Events, sound, session.ModeTranscript); writeErr != nil {
		t.Fatalf("WriteFile: %v", writeErr)
	}

	transcript, recovered, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("R5 violated: a failed open kept the lease: %v", err)
	}
	if recovered.Reclaimed != nil {
		t.Errorf("R5 violated: a failed open looked like a death: %+v", recovered.Reclaimed)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

// TestAHeldSessionCanBeCopied, because that is what the refusal tells the person to do.
func TestAHeldSessionCanBeCopied(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	original, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}
	defer func() { _ = original.Close() }()

	copied, err := session.Copy(layout, "copy", time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("R6 violated: a held session could not be copied: %v", err)
	}
	transcript, _, err := session.LoadPersistent(copied)
	if err != nil {
		t.Fatalf("R6 violated: the copy could not be opened: %v", err)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}
