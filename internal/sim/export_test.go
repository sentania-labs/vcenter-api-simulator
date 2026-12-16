package sim

import "time"

// SetEmptyWaitCap shortens the cap on parked empty-version waits for a test
// and returns a func that restores it.
func SetEmptyWaitCap(d time.Duration) func() {
	old := emptyWaitCap.Swap(int64(d))
	return func() { emptyWaitCap.Store(old) }
}
