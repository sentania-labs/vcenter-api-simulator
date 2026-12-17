package sim_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// deadlineTripper records the deadline of the one call made through it.
type deadlineTripper struct {
	deadline time.Time
	bounded  bool
}

func (d *deadlineTripper) RoundTrip(ctx context.Context, _, _ soap.HasFault) error {
	d.deadline, d.bounded = ctx.Deadline()
	return errors.New("not sent")
}

// A wait that never answers has to end: the call carries a deadline of the
// wait it asked for plus the watchdog, so a hung collector fails its test
// and does not hold the package until go test's timeout.
func TestTryWaitIsBounded(t *testing.T) {
	d := &deadlineTripper{}
	start := time.Now()
	_, _ = tryWait(d, types.ManagedObjectReference{Type: "PropertyCollector", Value: "pc"}, "", 3)
	if !d.bounded {
		t.Fatal("the wait was sent with no deadline")
	}
	if over := d.deadline.Sub(start); over < 3*time.Second || over > 3*time.Second+waitWatchdog+time.Second {
		t.Errorf("deadline %v after the call, want 3s of wait plus %v", over, waitWatchdog)
	}
}
