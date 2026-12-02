// White-box: the failure modes are made by injecting a writer that fails on demand.
//
//nolint:testpackage // the subject is unexported
package session

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pretty-reasonix/internal/contract/provider"
)

// fakeFile is an in-memory file that can be told to fail a Write (including a short write that puts some bytes in
// and then errors), a Sync, or a Truncate. It records every byte it has written so a test can assert the exact
// bytes of the log afterwards.
type fakeFile struct {
	data        []byte
	failWrite   bool
	shortWrite  int // if >= 0, write only this many bytes and then error
	failSync    bool
	truncateErr bool
}

func (f *fakeFile) Write(p []byte) (int, error) {
	if f.failWrite {
		if f.shortWrite >= 0 && f.shortWrite < len(p) {
			f.data = append(f.data, p[:f.shortWrite]...)
			return f.shortWrite, errors.New("short write")
		}
		return 0, errors.New("write failed")
	}
	f.data = append(f.data, p...)
	return len(p), nil
}

func (f *fakeFile) Sync() error {
	if f.failSync {
		return errors.New("sync failed")
	}
	return nil
}

func (f *fakeFile) Truncate(n int64) error {
	if f.truncateErr {
		return errors.New("truncate failed")
	}
	if int64(len(f.data)) < n {
		return errors.New("truncate past end")
	}
	f.data = f.data[:n]
	return nil
}

func (*fakeFile) Close() error { return nil }

func newTestLog(t *testing.T) (*Log, *fakeFile, *fakeFile) {
	t.Helper()
	events := &fakeFile{}
	canonical := &fakeFile{}
	return &Log{events: events, canonical: canonical, eventLen: 0, canonicalLen: 0}, events, canonical
}

func msg(content string) Message {
	return Message{ID: content, Role: provider.RoleUser, Content: content}
}

// chainOfBytes asserts the event log's bytes replay as a valid chain.
func chainOfBytes(t *testing.T, body []byte) (int, int, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "events.log")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return chainOf(path)
}

func TestFailedEventWriteTruncatesBack(t *testing.T) {
	t.Parallel()
	log, events, _ := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	before := append([]byte(nil), events.data...)

	events.failWrite = true
	events.shortWrite = -1
	if err := log.Append(msg("second")); err == nil {
		t.Fatal("the write did not fail, so there is nothing to test")
	}
	events.failWrite = false
	if string(events.data) != string(before) {
		t.Errorf("event log after failed write: got %q, want %q", events.data, before)
	}
	if log.revision != 1 || log.length != 1 {
		t.Errorf("counters after failed write: revision=%d length=%d, want 1/1", log.revision, log.length)
	}
	if err := log.Append(msg("second")); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if log.revision != 2 || log.length != 2 {
		t.Errorf("counters after retry: revision=%d length=%d, want 2/2", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain after retry: %v", err)
	}
}

func TestShortEventWriteLeavesNoPartialLine(t *testing.T) {
	t.Parallel()
	log, events, _ := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	before := append([]byte(nil), events.data...)

	events.failWrite = true
	events.shortWrite = 3
	if err := log.Append(msg("second")); err == nil {
		t.Fatal("the short write did not fail")
	}
	if string(events.data) != string(before) {
		t.Errorf("event log after short write: got %q, want %q", events.data, before)
	}
	if log.revision != 1 || log.length != 1 {
		t.Errorf("counters: revision=%d length=%d, want 1/1", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain after short write: %v", err)
	}
}

func TestFailedEventSyncTruncatesBack(t *testing.T) {
	t.Parallel()
	log, events, _ := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	before := append([]byte(nil), events.data...)

	events.failSync = true
	if err := log.Append(msg("second")); err == nil {
		t.Fatal("the sync did not fail")
	}
	if string(events.data) != string(before) {
		t.Errorf("event log after failed sync: got %q, want %q", events.data, before)
	}
	if log.revision != 1 || log.length != 1 {
		t.Errorf("counters: revision=%d length=%d, want 1/1", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain after failed sync: %v", err)
	}
}

func TestTruncationFailureMarksLogUnusable(t *testing.T) {
	t.Parallel()
	log, events, canonical := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	eventsBefore := append([]byte(nil), events.data...)
	canonicalBefore := append([]byte(nil), canonical.data...)

	events.failWrite = true
	events.shortWrite = -1
	events.truncateErr = true
	if err := log.Append(msg("second")); err == nil {
		t.Fatal("the write did not fail")
	}
	// The log is now unusable. Set every fake to succeed so the refusal is the only thing that can stop the
	// write, and assert both files are left byte-identical and both verbs refuse.
	events.failWrite = false
	events.truncateErr = false
	canonical.failWrite = false
	canonical.truncateErr = false
	if err := log.Append(msg("third")); err == nil {
		t.Fatal("Append after truncation failure should be refused")
	} else if !errors.Is(err, errLogUnusable) {
		t.Errorf("Append after truncation failure returned %v, want errLogUnusable", err)
	}
	if err := log.Replace([]Message{msg("x")}); err == nil {
		t.Fatal("Replace after truncation failure should be refused")
	} else if !errors.Is(err, errLogUnusable) {
		t.Errorf("Replace after truncation failure returned %v, want errLogUnusable", err)
	}
	if string(events.data) != string(eventsBefore) {
		t.Errorf("events changed after refusal: got %q, want %q", events.data, eventsBefore)
	}
	if string(canonical.data) != string(canonicalBefore) {
		t.Errorf("canonical changed after refusal: got %q, want %q", canonical.data, canonicalBefore)
	}
}

func TestCanonicalFailureCommitsRecord(t *testing.T) {
	t.Parallel()
	log, events, canonical := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}

	canonical.failWrite = true
	canonical.shortWrite = -1
	err := log.Append(msg("second"))
	if err == nil {
		t.Fatal("the canonical write did not fail")
	}
	if !errors.Is(err, ErrCanonicalWrite) {
		t.Errorf("error %v is not ErrCanonicalWrite", err)
	}
	if errors.Is(err, ErrChainBroken) {
		t.Errorf("canonical error looks like an event-log failure: %v", err)
	}
	if log.revision != 2 || log.length != 2 {
		t.Errorf("counters: revision=%d length=%d, want 2/2", log.revision, log.length)
	}
	canonical.failWrite = false
	if err := log.Append(msg("third")); err != nil {
		t.Fatalf("Append after canonical failure: %v", err)
	}
	if log.revision != 3 || log.length != 3 {
		t.Errorf("counters after next append: revision=%d length=%d, want 3/3", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain after canonical failure: %v", err)
	}
}

func TestCanonicalSyncFailureCommitsRecord(t *testing.T) {
	t.Parallel()
	log, events, canonical := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	canonicalBefore := append([]byte(nil), canonical.data...)
	canonical.failSync = true
	if err := log.Append(msg("second")); !errors.Is(err, ErrCanonicalWrite) {
		t.Fatalf("error %v is not ErrCanonicalWrite", err)
	}
	// A line whose sync failed may or may not be on disk, so it is taken back out: the view stays a prefix of the
	// record rather than holding a line nobody can say was saved.
	if string(canonical.data) != string(canonicalBefore) {
		t.Errorf("canonical after failed sync: got %q, want %q", canonical.data, canonicalBefore)
	}
	if log.revision != 2 || log.length != 2 {
		t.Errorf("counters: revision=%d length=%d, want 2/2", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain: %v", err)
	}
}

func TestShortCanonicalWriteIsTruncatedBack(t *testing.T) {
	t.Parallel()
	log, events, canonical := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	canonicalBefore := append([]byte(nil), canonical.data...)

	canonical.failWrite = true
	canonical.shortWrite = 5
	if err := log.Append(msg("second")); err == nil {
		t.Fatal("the short canonical write did not fail")
	}
	if string(canonical.data) != string(canonicalBefore) {
		t.Errorf("canonical after short write: got %q, want %q", canonical.data, canonicalBefore)
	}
	if log.revision != 2 || log.length != 2 {
		t.Errorf("counters: revision=%d length=%d, want 2/2", log.revision, log.length)
	}
	if _, _, err := chainOfBytes(t, events.data); err != nil {
		t.Errorf("chain after short canonical write: %v", err)
	}

	canonical.failWrite = false
	if err := log.Append(msg("second")); err != nil {
		t.Fatalf("retry after short canonical write: %v", err)
	}
	// The next append writes a clean line; the file holds the two appends, one per line, no fragment.
	lines := strings.Split(strings.TrimSuffix(string(canonical.data), "\n"), "\n")
	if len(lines) != 2 {
		t.Errorf("canonical lines: got %d, want 2: %q", len(lines), canonical.data)
	}
}

func TestCanonicalTruncationFailureMarksLogUnusable(t *testing.T) {
	t.Parallel()
	log, _, canonical := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	canonical.failWrite = true
	canonical.shortWrite = -1
	canonical.truncateErr = true
	if err := log.Append(msg("second")); !errors.Is(err, ErrCanonicalWrite) {
		t.Fatalf("error %v is not ErrCanonicalWrite", err)
	}
	canonical.failWrite = false
	canonical.truncateErr = false
	if err := log.Append(msg("third")); err == nil {
		t.Fatal("Append after canonical truncation failure should be refused")
	} else if !errors.Is(err, errLogUnusable) {
		t.Errorf("Append after canonical truncation failure returned %v, want errLogUnusable", err)
	}
}

// failWrap delegates to a real *os.File and fails a Write on demand, including a short write that lands a few
// bytes and then returns an error.
type failWrap struct {
	inner      *os.File
	failWrite  bool
	shortWrite int
}

func (w *failWrap) Write(p []byte) (int, error) {
	if w.failWrite {
		if w.shortWrite >= 0 && w.shortWrite < len(p) {
			n, err := w.inner.Write(p[:w.shortWrite])
			if err == nil {
				err = errors.New("short write")
			}
			return n, err
		}
		return 0, errors.New("injected write failure")
	}
	return w.inner.Write(p)
}

func (w *failWrap) Sync() error            { return w.inner.Sync() }
func (w *failWrap) Truncate(n int64) error { return w.inner.Truncate(n) }
func (w *failWrap) Close() error           { return w.inner.Close() }

func TestResumedLogTruncatesBackToPreExistingLength(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "events.log")
	canonicalPath := filepath.Join(dir, "canonical.jsonl")

	// Build a real log with a few committed records, then close it.
	log, err := CreateLog(eventsPath, canonicalPath)
	if err != nil {
		t.Fatalf("CreateLog: %v", err)
	}
	if err = log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err = log.Append(msg("second")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err = log.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// Reopen the log: CreateLog reads the chain, and the Log carries the existing length forward.
	resumed, err := CreateLog(eventsPath, canonicalPath)
	if err != nil {
		t.Fatalf("CreateLog resume: %v", err)
	}
	file, ok := resumed.events.(*os.File)
	if !ok {
		t.Fatalf("events is %T, want *os.File", resumed.events)
	}
	wrapped := &failWrap{inner: file, shortWrite: -1}
	resumed.events = wrapped
	wrapped.failWrite = true

	if err = resumed.Append(msg("third")); err == nil {
		t.Fatal("the write did not fail")
	}
	wrapped.failWrite = false

	after, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("ReadFile after failure: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("event log after failed write: got %q, want %q", after, before)
	}
	if resumed.revision != 2 || resumed.length != 2 {
		t.Errorf("counters: revision=%d length=%d, want 2/2", resumed.revision, resumed.length)
	}
	if err = resumed.Append(msg("third")); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if resumed.revision != 3 || resumed.length != 3 {
		t.Errorf("counters after retry: revision=%d length=%d, want 3/3", resumed.revision, resumed.length)
	}
	afterRetry, err := os.ReadFile(eventsPath)
	if err != nil {
		t.Fatalf("ReadFile after retry: %v", err)
	}
	if _, _, err = chainOfBytes(t, afterRetry); err != nil {
		t.Errorf("chain after retry: %v", err)
	}
	if err = resumed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestEventLenTracksFileSize(t *testing.T) {
	t.Parallel()
	log, events, _ := newTestLog(t)
	if err := log.Append(msg("first")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if log.eventLen != int64(len(events.data)) {
		t.Errorf("eventLen=%d, want %d", log.eventLen, len(events.data))
	}
}

// TestAResumedCanonicalViewKeepsItsLines is the canonical half of the resumed-log test: the view's length is read from
// the file when the log is reopened, so a short write truncates back to the lines already there rather than to zero.
func TestAResumedCanonicalViewKeepsItsLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eventsPath := filepath.Join(dir, "events.log")
	canonicalPath := filepath.Join(dir, "canonical.jsonl")

	first, err := CreateLog(eventsPath, canonicalPath)
	if err != nil {
		t.Fatalf("CreateLog: %v", err)
	}
	for _, text := range []string{"first", "second"} {
		if err = first.Append(msg(text)); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err = first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	before, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	resumed, err := CreateLog(eventsPath, canonicalPath)
	if err != nil {
		t.Fatalf("CreateLog resume: %v", err)
	}
	t.Cleanup(func() { _ = resumed.Close() })
	inner, ok := resumed.canonical.(*os.File)
	if !ok {
		t.Fatalf("canonical is %T, want *os.File", resumed.canonical)
	}
	resumed.canonical = &failWrap{inner: inner, failWrite: true, shortWrite: 4}

	if err = resumed.Append(msg("third")); !errors.Is(err, ErrCanonicalWrite) {
		t.Fatalf("error %v is not ErrCanonicalWrite", err)
	}
	after, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatalf("ReadFile after failure: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("canonical view after a short write: got %q, want %q", after, before)
	}
}
