//go:build unix

package scratch

import (
	"errors"
	"os"
	"syscall"
)

// tempEnv is the variable os.TempDir reads.
const tempEnv = "TMPDIR"

// canClaim says a directory can be told apart as a killed run's: a lock on a
// file in it is gone the moment its process is.
const canClaim = true

// tryLock takes an exclusive lock on f without waiting. The kernel drops the
// lock when the process ends, however it ends.
func tryLock(f *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		default:
			return false, err
		}
	}
}

func ownedByUs(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}
