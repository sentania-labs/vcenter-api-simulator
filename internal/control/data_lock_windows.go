package control

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func lockDataDirectory(path string) (*os.File, error) {
	name := filepath.Join(path, ".writer-lock")
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	// An open handle with sharing disabled owns the lock until it is closed.
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, syscall.Errno(32)) { // ERROR_SHARING_VIOLATION
		return nil, errDataDirectoryInUse
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), name), nil
}
