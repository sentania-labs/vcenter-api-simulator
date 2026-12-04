// Package scratch gives one simulator process a single directory for
// everything it writes to temporary storage.
//
// The simulated vCenter keeps a directory tree per datastore under the
// temporary directory, a few hundred files for a small inventory. Each
// vCenter built removes its own on Close, but a process that is killed
// removes nothing, and directories with random names pile up until the
// volume runs out of space or inodes.
//
// A Dir is named for the instance it serves (the data directory), so the
// same instance finds the same directory again: it is emptied when the
// instance starts and removed when it stops. A killed run therefore leaves
// at most this one directory, and the next start of the same instance
// cleans it. Nothing else in the temporary directory is ever touched.
package scratch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// lockName is the file inside a Dir whose lock says a live process owns it.
const lockName = ".lock"

// Dir is a process's scratch directory.
type Dir struct {
	path string
	lock *os.File // nil for a directory no other process can find
	once sync.Once
	err  error
}

// Open returns the scratch directory of the instance whose data directory is
// instance, under the temporary directory, emptied of whatever a killed run
// of that instance left in it. When a live process holds that directory (a
// second simulator started on the same data directory), or the name is taken
// by something this user does not own, Open returns a directory of its own
// instead, so one process never removes what another is using.
func Open(instance string) (*Dir, error) {
	abs, err := filepath.Abs(instance)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(abs))
	name := "vcsimulator-" + hex.EncodeToString(sum[:8])
	base := os.TempDir()
	path := filepath.Join(base, name)
	// A stopping process removes the directory while this one opens it, so
	// what was opened can be gone a moment later: try again a few times.
	for attempt := 0; canClaim && attempt < 10; attempt++ {
		d, retry, err := claim(path)
		if err != nil {
			return nil, err
		}
		if d != nil {
			return d, nil
		}
		if !retry {
			break
		}
	}
	own, err := os.MkdirTemp(base, name+"-")
	if err != nil {
		return nil, err
	}
	return &Dir{path: own}, nil
}

// claim takes the directory at path for this process. It returns nil without
// an error when the directory belongs to someone else; retry says the
// directory changed underneath and another attempt may succeed.
func claim(path string) (d *Dir, retry bool, err error) {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, false, err
	}
	// The name is predictable and the temporary directory is shared: only a
	// real directory of this user's is taken, never a link to somewhere else.
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() || !ownedByUs(info) {
		return nil, false, nil
	}
	lockPath := filepath.Join(path, lockName)
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	held, err := tryLock(lock)
	if err != nil || !held {
		lock.Close()
		return nil, false, err
	}
	// The previous owner may have removed the directory between the open and
	// the lock: the lock must be on the file that is there now.
	now, err := os.Stat(lockPath)
	mine, ferr := lock.Stat()
	if err != nil || ferr != nil || !os.SameFile(now, mine) {
		lock.Close()
		return nil, true, nil
	}
	d = &Dir{path: path, lock: lock}
	if err := d.empty(); err != nil {
		lock.Close()
		return nil, false, fmt.Errorf("scratch: clean %s: %w", path, err)
	}
	return d, false, nil
}

// empty removes what a killed run left behind, keeping the lock.
func (d *Dir) empty() error {
	names, err := d.Entries()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := os.RemoveAll(filepath.Join(d.path, name)); err != nil {
			return err
		}
	}
	return nil
}

// Entries names what the process has in the directory now.
func (d *Dir) Entries() ([]string, error) {
	entries, err := os.ReadDir(d.path)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Name() != lockName {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// Path is the directory.
func (d *Dir) Path() string { return d.path }

// Use makes the directory this process's temporary directory, so that what
// the embedded vCenter simulator creates with os.MkdirTemp lands inside it.
func (d *Dir) Use() error { return os.Setenv(tempEnv, d.path) }

// Close removes the directory and everything in it. It is safe to call more
// than once and from more than one goroutine.
func (d *Dir) Close() error {
	d.once.Do(func() {
		// Removed while the lock is still held, so a process starting now
		// either sees the lock and keeps away or finds the directory gone.
		// Tried more than once: a vCenter still being built may add a file
		// while the tree is being removed.
		for attempt := 0; attempt < 3; attempt++ {
			if d.err = os.RemoveAll(d.path); d.err == nil {
				break
			}
		}
		if d.lock != nil {
			d.lock.Close()
		}
	})
	return d.err
}
