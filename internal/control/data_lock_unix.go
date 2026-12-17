//go:build unix

package control

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func lockDataDirectory(path string) (*os.File, error) {
	// Keep the lock inode in place. Network filesystems may require a
	// writable descriptor for an exclusive lock.
	name := filepath.Join(path, ".writer-lock")
	fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("writer lock is not a regular file")
	}
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err == nil {
		return f, nil
	}
	f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, errDataDirectoryInUse
	}
	return nil, err
}
