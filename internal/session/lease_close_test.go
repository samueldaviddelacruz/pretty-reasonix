// White-box: a write that fails is made by closing the log's file underneath it.
//
//nolint:testpackage // the subject is unexported
package session

import (
	"errors"
	"os"
	"testing"

	"pretty-reasonix/internal/contract/provider"
)

// TestASessionThatCouldNotSaveIsStillGivenBack: the close that reports lost history must not also keep the session locked.
func TestASessionThatCouldNotSaveIsStillGivenBack(t *testing.T) {
	t.Parallel()
	layout := NewLayout(t.TempDir(), "sess")
	transcript, err := NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	if closeErr := transcript.log.events.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	transcript.Append(Message{ID: "m1", Role: provider.RoleUser, Content: "lost"})
	failed := transcript.WriteError()
	if failed == nil {
		t.Fatal("the write did not fail, so there is nothing to test")
	}

	if closeErr := transcript.Close(); !errors.Is(closeErr, failed) {
		t.Errorf("Close returned %v, want the first write error %v", closeErr, failed)
	}
	if body, readErr := os.ReadFile(layout.Lock); readErr != nil || len(body) != 0 {
		t.Errorf("the lock file holds %q (%v), so the next open would report a death", body, readErr)
	}
	again, _, err := LoadPersistent(layout)
	if err != nil {
		t.Fatalf("the session stayed locked: %v", err)
	}
	_ = again.Close()
}

// TestAnOpenThatCannotReachItsLogHoldsNothing is the other way an open fails with the lease in hand.
func TestAnOpenThatCannotReachItsLogHoldsNothing(t *testing.T) {
	t.Parallel()
	layout := NewLayout(t.TempDir(), "sess")
	transcript, err := NewPersistent(layout)
	if err != nil {
		t.Fatalf("NewPersistent: %v", err)
	}
	if closeErr := transcript.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if removeErr := os.Remove(layout.Canonical); removeErr != nil {
		t.Fatalf("Remove: %v", removeErr)
	}
	if mkdirErr := os.Mkdir(layout.Canonical, ModeDir); mkdirErr != nil {
		t.Fatalf("Mkdir: %v", mkdirErr)
	}
	if _, _, openErr := LoadPersistent(layout); openErr == nil {
		t.Fatal("a directory was opened as a transcript, so there is nothing to test")
	}
	if removeErr := os.Remove(layout.Canonical); removeErr != nil {
		t.Fatalf("Remove: %v", removeErr)
	}

	again, recovered, err := LoadPersistent(layout)
	if err != nil || recovered.Reclaimed != nil {
		t.Fatalf("the failed open kept the session: %v, reclaimed %+v", err, recovered.Reclaimed)
	}
	_ = again.Close()
}
