package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrSessionInUse reports a session that is already open for writing, in this process or another.
var ErrSessionInUse = errors.New("the session is already in use")

// Holder is the process that has a session open for writing, as its lock file names it.
type Holder struct {
	PID  int    `json:"pid"`
	Host string `json:"host"`
}

// String names a holder for a person.
func (h Holder) String() string {
	if h.PID == 0 {
		return "another process"
	}
	return fmt.Sprintf("process %d on %s", h.PID, h.Host)
}

// InUseError is a refused open. It carries the holder rather than only printing it, so a frontend can offer more than a
// sentence.
type InUseError struct {
	ID     string
	Holder Holder
}

// Error names the holder and the way past it, because the refusal is the only place a person meets either.
func (e *InUseError) Error() string {
	return fmt.Sprintf("session %s is open in %s; add --copy to continue from a copy of it", e.ID, e.Holder)
}

// Is makes the error match ErrSessionInUse.
func (*InUseError) Is(target error) bool { return target == ErrSessionInUse }

// lease is the right to write a session: an exclusive lock on its lock file, kept as long as the session is open.
//
// A kernel lock rather than a file that exists or a PID that is alive: the kernel drops it when the process dies, so
// nothing has to guess, and a PID that has been reused cannot look like a holder.
type lease struct{ file *os.File }

// acquireLease takes a session's lease, and returns who held it and ended without closing it, or nil.
//
// The lock file's contents name the holder and are emptied on a clean release, so contents with no lock held mean the
// last holder died. The file itself is never deleted: deleting one that is locked would let two processes lock two
// different files with the same name.
func acquireLease(layout Layout) (*lease, *Holder, error) {
	// The lock is the first file of a new session, so the directory may not exist yet.
	if err := os.MkdirAll(layout.Dir, ModeDir); err != nil {
		return nil, nil, fmt.Errorf("creating the session directory: %w", err)
	}
	// Not truncated: until the lock is held, the contents belong to whoever holds it.
	file, err := os.OpenFile(layout.Lock, os.O_CREATE|os.O_RDWR, ModeTranscript)
	if err != nil {
		return nil, nil, fmt.Errorf("opening the session lock: %w", err)
	}
	locked, err := tryLock(file)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("taking the session lock: %w", err), file.Close())
	}
	body, readErr := io.ReadAll(file)
	if !locked {
		// Refused whether or not the contents could be read: who holds it is a courtesy, that it is held is the answer.
		_ = file.Close()
		return nil, nil, &InUseError{ID: idOf(layout), Holder: holderIn(body)}
	}

	held := &lease{file: file}
	if readErr != nil {
		return nil, nil, errors.Join(fmt.Errorf("reading the session lock: %w", readErr), held.release())
	}
	if nameErr := held.name(); nameErr != nil {
		return nil, nil, errors.Join(fmt.Errorf("naming the session's holder: %w", nameErr), held.release())
	}
	if len(body) == 0 {
		return held, nil, nil
	}
	previous := holderIn(body)
	return held, &previous, nil
}

// name writes this process into the lock file, replacing whatever was there.
func (l *lease) name() error {
	// A host that cannot be named still leaves a PID worth knowing.
	host, _ := os.Hostname()
	body, err := json.Marshal(Holder{PID: os.Getpid(), Host: host})
	if err != nil {
		return err
	}
	// Emptied first, because a shorter name over a longer one would leave the end of the old one behind.
	if truncateErr := l.file.Truncate(0); truncateErr != nil {
		return truncateErr
	}
	_, err = l.file.WriteAt(body, 0)
	return err
}

// release gives the lease back, once. The contents are emptied while the lock is still held, because afterwards they may
// be somebody else's.
func (l *lease) release() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	return errors.Join(file.Truncate(0), unlock(file), file.Close())
}

// holderIn reads a lock file's contents, or the zero holder when they do not name one.
func holderIn(body []byte) Holder {
	var holder Holder
	if err := json.Unmarshal(body, &holder); err != nil {
		return Holder{}
	}
	return holder
}
