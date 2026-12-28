//go:build unix && !solaris && !aix

package agent

import (
	"os"
	"syscall"
)

// acquireLock takes an exclusive, non-blocking advisory lock on file so that
// a single agent owns an output path; closing file releases the lock.
// solaris and aix are excluded because their syscall packages expose
// FcntlFlock but not Flock.
func acquireLock(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
