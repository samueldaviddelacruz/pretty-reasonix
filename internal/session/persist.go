package session

import (
	"errors"
	"fmt"
)

// NewPersistent makes a transcript that writes every message to a session's log as well as keeping it.
//
// This is the whole of persistence: the controller already appends to a transcript, so a transcript that also writes
// means the turn loop needs no knowledge that disks exist. The same shape as the sink boundary — one port, two
// implementations — applied to storage.
//
// It refuses an id already in use rather than appending into another session's log: a collision in a name is a bug at
// the call site, and the alternative is silently mixing two conversations together. Reading an existing session is
// LoadPersistent's job, and the two are separate so the mistake cannot be made by choosing the wrong function.
func NewPersistent(layout Layout) (*Transcript, error) {
	if fileExists(layout.Events) {
		return nil, fmt.Errorf("%w: %s", ErrSessionExists, layout.Events)
	}
	// The lease is taken before anything is created or written: a session open anywhere, in this process or another,
	// is refused, and a refused open changes nothing on disk.
	held, _, err := acquireLease(layout)
	if err != nil {
		return nil, err
	}
	if createErr := Create(layout); createErr != nil {
		return nil, errors.Join(createErr, held.release())
	}
	log, err := CreateLog(layout.Events, layout.Canonical)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("opening the session: %w", err), held.release())
	}
	return &Transcript{log: log, lease: held}, nil
}

// LoadPersistent opens an existing session and fills the transcript from its log, salvaging a torn tail.
//
// It is separate from NewPersistent because the two differ in one decision that matters: a new session must not read a
// damaged file, and a resumed one must not overwrite one. Recovering here rather than in the caller means the notice
// about what was set aside travels with the transcript that lost it.
func LoadPersistent(layout Layout) (*Transcript, Recovered, error) {
	// The lease is taken before Recover runs: salvaging would read the log while another process may be writing it,
	// and the salvage could cut the live process's half-written record off.
	held, reclaimed, err := acquireLease(layout)
	if err != nil {
		return nil, Recovered{}, err
	}
	recovered, err := Recover(layout)
	if err != nil {
		return nil, Recovered{}, errors.Join(err, held.release())
	}
	recovered.Reclaimed = reclaimed
	log, err := CreateLog(layout.Events, layout.Canonical)
	if err != nil {
		return nil, Recovered{}, errors.Join(fmt.Errorf("opening the session: %w", err), held.release())
	}
	return &Transcript{messages: recovered.Messages, log: log, lease: held}, recovered, nil
}
