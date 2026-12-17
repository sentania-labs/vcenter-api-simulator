//go:build !unix && !windows

package control

import (
	"errors"
	"os"
)

func lockDataDirectory(string) (*os.File, error) {
	return nil, errors.New("data directory locking is unsupported on this platform")
}
