//go:build darwin || linux

package session

import (
	"errors"
	"os"
	"syscall"
)

// tryLock takes an exclusive lock on an open file without waiting, and reports false when another open file holds it.
//
// Any other failure is an error rather than "not held": a filesystem that cannot lock is one where nothing would stop a
// second writer, and continuing without the lease is what the lease exists to prevent.
func tryLock(file *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		case !errors.Is(err, syscall.EINTR):
			return false, err
		}
	}
}

// unlock gives a lock back.
//
// Closing the file is not enough: a child process being started shares the open file until it execs, and the kernel
// keeps the lock until the last copy is closed. A session closed while a tool was starting would look held.
func unlock(file *os.File) error { return syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }
