package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrSessionInUse is returned when a session is already open somewhere — this process or another.
var ErrSessionInUse = errors.New("the session is already in use")

// Holder names who holds a session, as JSON in the lock file. Contents with no lock held mean the last holder died.
type Holder struct {
	PID  int    `json:"pid"`
	Host string `json:"host"`
}

// String renders the holder for a person: `process 123 on name`, or `another process` when the PID is unknown.
func (h Holder) String() string {
	if h.PID == 0 {
		return "another process"
	}
	return fmt.Sprintf("process %d on %s", h.PID, h.Host)
}

// InUseError is the refusal for a session that is open. It names the session and who holds it, and says what to do.
type InUseError struct {
	ID     string
	Holder Holder
}

func (e *InUseError) Error() string {
	return fmt.Sprintf("session %s is in use by %s; start another with --copy", e.ID, e.Holder)
}

// Is reports whether target is ErrSessionInUse.
func (*InUseError) Is(target error) bool { return target == ErrSessionInUse }

// lease is an exclusive flock on a session's lock file, held as long as the session is open. The kernel drops it
// when the process dies, so nothing has to guess whether a PID is alive.
type lease struct {
	file *os.File
}

// release empties the lock file's contents while still holding the lock — no other holder may start a session
// there first — then releases the lock and closes the descriptor. Closing alone is not enough: a child process
// started by us shares the open file until it execs, and the kernel keeps the lock until the last copy is closed.
func (l *lease) release() {
	if l == nil || l.file == nil {
		return
	}
	_ = l.file.Truncate(0)
	_ = flock(l.file.Fd(), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// acquireLease takes the session's lease and returns the holder the lock file's contents name, or nil when the
// file was empty. A held lease returns an *InUseError.
func acquireLease(layout Layout) (*lease, *Holder, error) {
	file, err := os.OpenFile(layout.Lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("opening the session lock: %w", err)
	}
	// EINTR is retried: an interrupted call is not a reason to refuse the session.
	for {
		err = flock(file.Fd(), syscall.LOCK_EX|syscall.LOCK_NB)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// Refused: report who holds it without touching anything, including the lock file's contents.
			holder := readHolder(layout.Lock)
			_ = file.Close()
			return nil, nil, &InUseError{ID: sessionID(layout), Holder: holder}
		}
		_ = file.Close()
		return nil, nil, fmt.Errorf("taking the session lock: %w", err)
	}

	// Contents with no lock held mean the last holder died: read them before overwriting them.
	reclaimed := readHolderPointer(layout.Lock)

	// Write our identity only once the lock is held.
	host, _ := os.Hostname()
	body, err := json.Marshal(Holder{PID: os.Getpid(), Host: host})
	if err != nil {
		_ = flock(file.Fd(), syscall.LOCK_UN)
		_ = file.Close()
		return nil, nil, fmt.Errorf("naming the session holder: %w", err)
	}
	if err := file.Truncate(0); err != nil {
		_ = flock(file.Fd(), syscall.LOCK_UN)
		_ = file.Close()
		return nil, nil, fmt.Errorf("naming the session holder: %w", err)
	}
	if _, err := file.Write(append(body, '\n')); err != nil {
		_ = flock(file.Fd(), syscall.LOCK_UN)
		_ = file.Close()
		return nil, nil, fmt.Errorf("naming the session holder: %w", err)
	}
	return &lease{file: file}, reclaimed, nil
}

// readHolder reads the lock file's contents, returning a zero holder when they cannot be read.
func readHolder(path string) Holder {
	holder := readHolderPointer(path)
	if holder == nil {
		return Holder{}
	}
	return *holder
}

// readHolderPointer returns a non-nil holder when the file has contents: the named holder, or a zero holder when
// the contents cannot be read as one. Nil means the file was empty, i.e. nothing to reclaim.
func readHolderPointer(path string) *Holder {
	body, err := os.ReadFile(path) //nolint:gosec // G304: the path names the session's own lock file
	if err != nil {
		return nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var holder Holder
	if err := json.Unmarshal(body, &holder); err != nil {
		return &Holder{}
	}
	return &holder
}

// sessionID derives the session id from the lock file's name: `<id>.lock`.
func sessionID(layout Layout) string {
	base := filepath.Base(layout.Lock)
	return strings.TrimSuffix(base, ".lock")
}
