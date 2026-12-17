package scenario

import (
	"testing"
	"time"
)

// watchdog is how long a timed test lets its work run before failing it:
// work that hangs fails its own test in a minute, by name, and does not
// hold the package until go test's timeout.
const watchdog = time.Minute

// finishes runs f on its own goroutine and reports how long it took, and
// false when f had not returned after limit. It does not wait longer: a
// hung f is left behind.
func finishes(limit time.Duration, f func()) (time.Duration, bool) {
	start := time.Now()
	done := make(chan struct{})
	go func() {
		// f may end its goroutine through t.Fatal; that still counts as
		// returning.
		defer close(done)
		f()
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return time.Since(start), true
	case <-timer.C:
		return time.Since(start), false
	}
}

// A watchdog that is only read after the work returns bounds nothing: work
// that hangs must be given up on at the limit.
func TestFinishesGivesUpOnHungWork(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	_, done := finishes(50*time.Millisecond, func() {
		select {
		case <-release:
		case <-time.After(3 * time.Second):
		}
	})
	if done || time.Since(start) > 2*time.Second {
		t.Errorf("hung work was waited for: done %v after %v", done, time.Since(start))
	}
	if d, done := finishes(time.Minute, func() {}); !done || d > time.Second {
		t.Errorf("work that returns at once: done %v after %v", done, d)
	}
}
