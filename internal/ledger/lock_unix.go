//go:build unix

package ledger

import "syscall"

// lockExclusive takes an exclusive lock on an open file, waiting for whoever holds it.
//
// Waiting rather than refusing, unlike the scratch directory's lock: a ledger is held for one line
// or one rewrite, so whoever holds it lets go in milliseconds, and a sweep that gave up instead
// would lose the verdict it was trying to keep.
func lockExclusive(fd uintptr) error {
	return syscall.Flock(int(fd), syscall.LOCK_EX)
}
