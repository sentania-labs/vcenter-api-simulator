package sim_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// A real vCenter (9.1.1, capture in #58) numbers what a client sees: the
// truncated pages of a first set carry 0_1, 0_2, ...; a completed set and
// every later update set carry an integer that rises by one per set; a
// timeout carries nothing. vcsim answered '-' and then 'P' on every page.

type versionStep struct {
	version   string
	truncated bool
	enters    int
	modifies  int
	elapsed   time.Duration
	none      bool // no returnval
}

func (p *pagingEnv) step(t *testing.T, version string, maxWait int32) versionStep {
	t.Helper()
	start := time.Now()
	r, err := methods.WaitForUpdatesEx(context.Background(), p.client, &types.WaitForUpdatesEx{This: p.pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(maxWait), MaxObjectUpdates: 300}})
	if err != nil {
		t.Fatalf("wait %q: %v", version, err)
	}
	s := versionStep{elapsed: time.Since(start)}
	u := r.Returnval
	if u == nil {
		s.none = true
		return s
	}
	s.version = u.Version
	s.truncated = u.Truncated != nil && *u.Truncated
	// modifies counts objects: vcsim sends one entry per change where
	// vCenter merges them (not changed here).
	modified := map[types.ManagedObjectReference]bool{}
	for _, f := range u.FilterSet {
		for _, o := range f.ObjectSet {
			switch o.Kind {
			case types.ObjectUpdateKindEnter:
				s.enters++
			case types.ObjectUpdateKindModify:
				if !modified[o.Obj] {
					s.modifies++
				}
				modified[o.Obj] = true
			}
		}
	}
	return s
}

func (s versionStep) String() string {
	if s.none {
		return fmt.Sprintf("no returnval after %v", s.elapsed.Round(time.Millisecond))
	}
	return fmt.Sprintf("version %q truncated %v enter %d modify %d", s.version, s.truncated, s.enters, s.modifies)
}

// followSet follows a set from version and checks each page: truncated
// pages carry want[i] (0_1, 0_2, ...), the last carries want[len-1].
func (p *pagingEnv) followSet(t *testing.T, version string, want []string, enters int) string {
	t.Helper()
	total := 0
	for i, w := range want {
		s := p.step(t, version, 3)
		last := i == len(want)-1
		if s.none || s.version != w || s.truncated == last {
			t.Fatalf("page %d (sent %q): got %v, want version %q truncated %v", i+1, version, s, w, !last)
		}
		total += s.enters
		version = s.version
	}
	if total != enters {
		t.Fatalf("set entered %d objects, want %d", total, enters)
	}
	return version
}

func (p *pagingEnv) wantIdle(t *testing.T, version string) {
	t.Helper()
	if s := p.step(t, version, 1); !s.none || s.elapsed < 950*time.Millisecond {
		t.Fatalf("idle wait at %q: got %v, want no returnval after 1 s", version, s)
	}
}

// The real sequence (a) to (d), scaled to 320 VMs; vcsim, like vCenter,
// holds at most 100 objects in a page whatever maxObjectUpdates asks.
func TestVersionsFollowRealSequence(t *testing.T) {
	t.Cleanup(sim.SetEmptyWaitCap(time.Second))
	p := startPaging(t)
	ctx := context.Background()
	view := p.listView(t, nil)
	p.viewFilter(t, view, "ListView")

	// (a) empty version on an empty view: blocks, then nothing.
	if s := p.step(t, "", 1); !s.none {
		t.Fatalf("a0: got %v, want no returnval", s)
	}
	// 280 VMs: 0_1, 0_2, then the first integer.
	p.modify(t, view, p.vms[:280])
	version := p.followSet(t, "", []string{"0_1", "0_2", "1"}, 280)

	// (b) idle waits block and answer nothing; a change is one modify
	// set at the next integer.
	p.wantIdle(t, version)
	p.wantIdle(t, version)
	if _, err := methods.Rename_Task(ctx, p.client, &types.Rename_Task{This: p.vms[0], NewName: "versions-renamed"}); err != nil {
		t.Fatal(err)
	}
	s := p.step(t, version, 3)
	if s.none || s.version != "2" || s.truncated || s.enters != 0 || s.modifies != 1 {
		t.Fatalf("b4: got %v, want one modify at version \"2\"", s)
	}
	version = s.version
	p.wantIdle(t, version)

	// (c) adding 40 is one response with the next integer.
	p.modify(t, view, p.vms[280:])
	s = p.step(t, version, 3)
	if s.none || s.version != "3" || s.truncated || s.enters != 40 {
		t.Fatalf("c1: got %v, want 40 enters at version \"3\"", s)
	}
	version = s.version
	p.wantIdle(t, version)

	// (d) cancel, then an empty version: the full set again, ending at the
	// collector's current integer.
	if _, err := methods.CancelWaitForUpdates(ctx, p.client, &types.CancelWaitForUpdates{This: p.pc}); err != nil {
		t.Fatal(err)
	}
	version = p.followSet(t, "", []string{"0_1", "0_2", "0_3", "3"}, 320)
	p.wantIdle(t, version)
}

// A set of up to one page completes at once with an integer, and later
// sets rise by one each.
func TestVersionsSmallSet(t *testing.T) {
	p := startPaging(t)
	view := p.listView(t, p.vms[:10])
	p.viewFilter(t, view, "ListView")
	version := p.followSet(t, "", []string{"1"}, 10)
	p.modify(t, view, p.vms[10:20])
	if s := p.step(t, version, 3); s.version != "2" || s.enters != 10 {
		t.Fatalf("got %v, want 10 enters at version \"2\"", s)
	}
}

// A version this collector did not issue is treated as its current one, as
// before: it waits for the next change and gets no fault.
func TestVersionsUnknownVersion(t *testing.T) {
	p := startPaging(t)
	view := p.listView(t, p.vms[:10])
	p.viewFilter(t, view, "ListView")
	p.followSet(t, "", []string{"1"}, 10)
	for _, v := range []string{"77", "0_9", "not-a-version"} {
		p.wantIdle(t, v)
	}
	p.modify(t, view, p.vms[10:12])
	if s := p.step(t, "77", 3); s.version != "2" || s.enters != 2 {
		t.Fatalf("got %v, want 2 enters at version \"2\"", s)
	}
}

// Each collector numbers its own sets; a collector made after another is
// destroyed starts again at 1.
func TestVersionsPerCollector(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	view := p.listView(t, p.vms[:10])
	p.viewFilter(t, view, "ListView")
	first := p.pc
	p.followSet(t, "", []string{"1"}, 10)
	p.modify(t, view, p.vms[10:12])
	p.step(t, "1", 3)

	other, err := methods.CreatePropertyCollector(ctx, p.client, &types.CreatePropertyCollector{This: p.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	p.pc = other.Returnval
	p.viewFilter(t, view, "ListView")
	p.followSet(t, "", []string{"1"}, 12)
	if _, err := methods.DestroyPropertyCollector(ctx, p.client, &types.DestroyPropertyCollector{This: first}); err != nil {
		t.Fatal(err)
	}
	again, err := methods.CreatePropertyCollector(ctx, p.client, &types.CreatePropertyCollector{This: p.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	p.pc = again.Returnval
	p.viewFilter(t, view, "ListView")
	p.followSet(t, "", []string{"1"}, 12)
}
