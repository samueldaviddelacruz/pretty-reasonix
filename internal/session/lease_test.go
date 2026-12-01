package session_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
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
		t.Fatalf("a second writer got %v, want ErrSessionInUse", err)
	}
	inUse, ok := errors.AsType[*session.InUseError](err)
	if !ok {
		t.Fatalf("the error is %T, want *InUseError", err)
	}
	if inUse.ID != "sess" || inUse.Holder.PID != first.Process.Pid {
		t.Errorf("the error names %q held by %d, want sess held by %d", inUse.ID, inUse.Holder.PID, first.Process.Pid)
	}
	for _, want := range []string{"sess", strconv.Itoa(first.Process.Pid), "--copy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message %q does not mention %s", err, want)
		}
	}
	after, readErr := os.ReadFile(layout.Events)
	if readErr != nil || string(after) != string(log) {
		t.Errorf("the refused writer changed the log (%v)", readErr)
	}
	if _, statErr := os.Stat(layout.Events + ".damaged"); statErr == nil {
		t.Error("the refused writer salvaged the holder's log")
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
		t.Fatalf("a dead process still holds the session: %v", err)
	}
	if recovered.Reclaimed == nil || recovered.Reclaimed.PID != dead.Process.Pid {
		t.Fatalf("Reclaimed is %+v, want process %d", recovered.Reclaimed, dead.Process.Pid)
	}
	if !strings.Contains(recovered.Notice(), strconv.Itoa(dead.Process.Pid)) {
		t.Errorf("the notice %q does not name process %d", recovered.Notice(), dead.Process.Pid)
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
			t.Fatalf("a closed session could not be opened: %v", err)
		}
		if recovered.Reclaimed != nil || recovered.Notice() != "" {
			t.Errorf("reclaimed %+v, notice %q after a clean close", recovered.Reclaimed, recovered.Notice())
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
		t.Errorf("a session being written was opened again: %v", loadErr)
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
		t.Fatalf("a failed open kept the lease: %v", err)
	}
	if recovered.Reclaimed != nil {
		t.Errorf("a failed open looked like a death: %+v", recovered.Reclaimed)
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
		t.Fatalf("a held session could not be copied: %v", err)
	}
	transcript, _, err := session.LoadPersistent(copied)
	if err != nil {
		t.Fatalf("the copy could not be opened: %v", err)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

// TestANewSessionMakesItsDirectory: the lock is the first file of a new session, so it is the one that meets a directory
// that does not exist yet.
func TestANewSessionMakesItsDirectory(t *testing.T) {
	t.Parallel()
	transcript, err := session.NewPersistent(session.NewLayout(filepath.Join(t.TempDir(), "home", "sessions"), "sess"))
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

// TestOneOfManyWritersWins, whoever asks first.
func TestOneOfManyWritersWins(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	const writers = 20
	opened := make(chan *session.Transcript, writers)
	var group sync.WaitGroup
	for range writers {
		group.Go(func() {
			transcript, _, err := session.LoadPersistent(layout)
			if err == nil {
				opened <- transcript
			} else if !errors.Is(err, session.ErrSessionInUse) {
				t.Errorf("a refused writer got %v", err)
			}
		})
	}
	group.Wait()
	if got := len(opened); got != 1 {
		t.Fatalf("%d of %d writers opened the session, want one", got, writers)
	}
	_ = (<-opened).Close()
}

// TestTheLockFileNamesOneHolder: longer contents from a dead holder must not show through, a refused open must not touch
// them, and a clean close empties a file that stays.
func TestTheLockFileNamesOneHolder(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	dead := `{"pid":77,"host":"` + strings.Repeat("h", 300) + `"}`
	if err := os.WriteFile(layout.Lock, []byte(dead), session.ModeTranscript); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	transcript, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}
	if _, _, refused := session.LoadPersistent(layout); !errors.Is(refused, session.ErrSessionInUse) {
		t.Fatalf("a held session was opened again: %v", refused)
	}

	body, err := os.ReadFile(layout.Lock)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var named session.Holder
	if decodeErr := json.Unmarshal(body, &named); decodeErr != nil || named.PID != os.Getpid() {
		t.Errorf("the lock file holds %q, want this process and nothing else (%v)", body, decodeErr)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	info, err := os.Stat(layout.Lock)
	if err != nil {
		t.Fatalf("a closed session's lock file is gone: %v", err)
	}
	if info.Size() != 0 || info.Mode().Perm() != session.ModeTranscript {
		t.Errorf("after a close the lock file is %d bytes with mode %v", info.Size(), info.Mode())
	}
}

// TestContentsThatNameNobodyAreStillAHolder: whatever is in the file, a lock that is held is held, and one that is not was
// left by somebody.
func TestContentsThatNameNobodyAreStillAHolder(t *testing.T) {
	t.Parallel()
	for _, contents := range []string{"garbage", `{"pid":`, " "} {
		_, layout := closedSession(t)
		if err := os.WriteFile(layout.Lock, []byte(contents), session.ModeTranscript); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		transcript, recovered, err := session.LoadPersistent(layout)
		if err != nil {
			t.Fatalf("%q: LoadPersistent: %v", contents, err)
		}
		if recovered.Reclaimed == nil || *recovered.Reclaimed != (session.Holder{}) {
			t.Errorf("%q: Reclaimed is %+v, want a holder nobody can name", contents, recovered.Reclaimed)
		}
		if writeErr := os.WriteFile(layout.Lock, []byte(contents), session.ModeTranscript); writeErr != nil {
			t.Fatalf("WriteFile: %v", writeErr)
		}
		if _, _, refused := session.LoadPersistent(layout); !errors.Is(refused, session.ErrSessionInUse) {
			t.Errorf("%q: a held session was opened again: %v", contents, refused)
		}
		if closeErr := transcript.Close(); closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}
	}
}

// TestASecondCloseLeavesTheNextHolderAlone: a deferred safety net runs after somebody else may have opened the session.
func TestASecondCloseLeavesTheNextHolderAlone(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	first, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	second, _, err := session.LoadPersistent(layout)
	if err != nil {
		t.Fatalf("LoadPersistent: %v", err)
	}
	defer func() { _ = second.Close() }()

	if closeErr := first.Close(); closeErr != nil {
		t.Errorf("a second Close returned %v", closeErr)
	}
	_, _, refused := session.LoadPersistent(layout)
	inUse, ok := errors.AsType[*session.InUseError](refused)
	if !ok || inUse.Holder.PID != os.Getpid() {
		t.Errorf("after a second Close of the first handle the session is %v, want it held by this process", refused)
	}
}

// TestAClosedSessionIsFreeWhileAChildIsStarting: a child shares this process's open files until it execs, so a lease that
// was only closed would stay held for as long as that takes.
func TestAClosedSessionIsFreeWhileAChildIsStarting(t *testing.T) {
	t.Parallel()
	_, layout := closedSession(t)
	stop := make(chan struct{})
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.CommandContext(context.Background(), os.Args[0], "-test.run=^$").Run()
				}
			}
		})
	}
	for range 200 {
		transcript, _, err := session.LoadPersistent(layout)
		if err != nil {
			t.Errorf("a closed session could not be opened: %v", err)
			break
		}
		_ = transcript.Close()
	}
	close(stop)
	group.Wait()
}
