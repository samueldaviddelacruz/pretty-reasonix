//go:build darwin || linux

package session

import "syscall"

// flock takes or releases an exclusive, non-blocking lock on an open file. It lives in its own file so the
// platform-specific system call is the only thing that knows the OS.
func flock(fd uintptr, how int) error {
	return syscall.Flock(int(fd), how)
}
