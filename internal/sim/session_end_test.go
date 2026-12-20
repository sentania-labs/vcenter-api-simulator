package sim_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// Tests for the findings of the review of the collector fixes' upstream
// ports, as they reach this simulator over HTTP.

func vmContainerView(t *testing.T, c *vim25.Client) types.ManagedObjectReference {
	t.Helper()
	v, err := methods.CreateContainerView(context.Background(), c, &types.CreateContainerView{
		This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder,
		Type: []string{"VirtualMachine"}, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	return v.Returnval
}

func throughContainerView(view types.ManagedObjectReference) types.ObjectSpec {
	return types.ObjectSpec{Obj: view, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}
}

// answersWithin runs f and reports whether it returned within d. A call that does
// not is left running: a deadlocked simulator cannot be closed.
func answersWithin(d time.Duration, f func()) bool {
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// A session that reads through a ContainerView is ended meanwhile: by an
// administrator's TerminateSession, and by its own Logout. The end answers,
// the reader finishes, and another session's task still completes. Ending a
// session held the session's registry while it told the views, and a reader
// held a view while it looked up the session's objects; the deadlock between
// them stopped every later task and object creation, whoever made it.
//
// The test holds the view's lock so that the reader and the end both queue
// for it, then lets them go; either may get it first.
func TestSessionEndsUnderContainerViewReaders(t *testing.T) {
	for _, how := range []string{"terminate", "logout"} {
		t.Run(how, func(t *testing.T) {
			p := startPaging(t)
			ctx := context.Background()
			stuck := func(format string, args ...any) {
				// The simulator cannot be closed while it is deadlocked,
				// and the test's cleanup would wait for it: a panic
				// outside the test's goroutine ends the binary at once.
				msg := fmt.Sprintf("%s: "+format, append([]any{t.Name()}, args...)...)
				go panic(msg)
				select {}
			}
			for round := 0; round < 12; round++ {
				reader, key := secondSession(t, p.env)
				view := vmContainerView(t, reader)
				spec := types.PropertyFilterSpec{ObjectSet: []types.ObjectSpec{throughContainerView(view)},
					PropSet: []types.PropertySpec{{Type: "VirtualMachine", PathSet: []string{"name", "runtime.powerState"}}}}
				read, ended := make(chan struct{}), make(chan error, 1)
				sim.LockedRef(p.sim, view, func() {
					go func() {
						defer close(read)
						methods.RetrievePropertiesEx(ctx, reader, &types.RetrievePropertiesEx{This: reader.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{spec}})
					}()
					time.Sleep(100 * time.Millisecond) // the reader queues for the view
					go func() {
						if how == "terminate" {
							ended <- session.NewManager(p.client).TerminateSession(ctx, []string{key})
						} else {
							ended <- session.NewManager(reader).Logout(ctx)
						}
					}()
					time.Sleep(100 * time.Millisecond) // and so does the end
				})
				var err error
				if !answersWithin(10*time.Second, func() { err = <-ended }) {
					renamed := answersWithin(5*time.Second, func() { rename(t, p.client, p.vms[0], "session-end-stuck") })
					stuck("round %d: %s did not answer in 10 s; another session's rename completed: %v", round, how, renamed)
				}
				if err != nil {
					t.Fatalf("round %d: %s: %v", round, how, err)
				}
				if !answersWithin(10*time.Second, func() { <-read }) {
					stuck("round %d: the reader did not finish in 10 s", round)
				}
				if !answersWithin(10*time.Second, func() { rename(t, p.client, p.vms[0], fmt.Sprintf("session-end-%s-%d", how, round)) }) {
					stuck("round %d: another session's rename did not complete in 10 s", round)
				}
			}
		})
	}
}

// A CreateContainerView that was dispatched before its session ended does
// not register its view after the session's listeners were removed: the
// view would hear of every object created from then on, for good.
func TestContainerViewOfEndedSessionListensToNothing(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	listeners := sim.HandlerCount(p.sim)
	for i := 0; i < 300; i++ {
		c, _ := secondSession(t, p.env)
		var wg sync.WaitGroup
		wg.Go(func() {
			// NotAuthenticated when the session has gone first
			methods.CreateContainerView(ctx, c, &types.CreateContainerView{This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder, Type: []string{"VirtualMachine"}, Recursive: true})
		})
		wg.Go(func() {
			time.Sleep(time.Duration(i%5) * 200 * time.Microsecond)
			if err := session.NewManager(c).Logout(ctx); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
	}
	if n := sim.HandlerCount(p.sim); n != listeners {
		t.Fatalf("%d update listeners after 300 sessions ended while creating a view, want the %d from before", n, listeners)
	}
}

// Calls made in parallel right after sign-in on the session's default
// collector all use one instance of it. Each first call made its own and
// the last registered won, with the continuation tokens and filters of the
// others.
func TestParallelFirstCallsShareTheDefaultCollector(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	t.Run("continuation tokens", func(t *testing.T) {
		lost := 0
		for round := 0; round < 100; round++ {
			c, _ := secondSession(t, p.env)
			// made on the ViewManager, so the collector is still untouched
			view := vmContainerView(t, c)
			pc := c.ServiceContent.PropertyCollector
			tokens := make([]string, 16)
			var wg sync.WaitGroup
			for i := range tokens {
				wg.Go(func() {
					r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{vmNameSpec(throughContainerView(view))}, Options: types.RetrieveOptions{MaxObjects: 1}})
					if err != nil {
						t.Error(err)
						return
					}
					tokens[i] = r.Returnval.Token
				})
			}
			wg.Wait()
			for _, token := range tokens {
				if _, err := continueRetrieval(c, token); err != nil {
					lost++
				}
			}
			if err := session.NewManager(c).Logout(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if lost != 0 {
			t.Fatalf("%d of 1600 continuation tokens could not be continued", lost)
		}
	})
	t.Run("filters", func(t *testing.T) {
		missing := 0
		for round := 0; round < 100; round++ {
			c, _ := secondSession(t, p.env)
			pc := c.ServiceContent.PropertyCollector
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Go(func() { createFilter(t, c, pc, vmNameSpec(types.ObjectSpec{Obj: p.vms[i]})) })
			}
			wg.Wait()
			r, err := methods.WaitForUpdatesEx(ctx, c, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}})
			if err != nil {
				t.Fatal(err)
			}
			if r.Returnval == nil || len(r.Returnval.FilterSet) != 8 {
				missing++
			}
			if err := session.NewManager(c).Logout(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if missing != 0 {
			t.Fatalf("in %d of 100 sessions the first wait did not report all 8 filters", missing)
		}
	})
}

// pendingPage creates a collector with a filter over every VM and answers
// its first page of ten; the rest stays pending.
func pendingPage(t *testing.T, p *pagingEnv) (types.ManagedObjectReference, *types.UpdateSet) {
	t.Helper()
	ctx := context.Background()
	created, err := methods.CreatePropertyCollector(ctx, p.client, &types.CreatePropertyCollector{This: p.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := created.Returnval
	createFilter(t, p.client, pc, vmNameSpec(throughContainerView(vmContainerView(t, p.client))))
	first := pageOf(t, p.client, pc, "", 10)
	if first == nil || !isTruncated(first) {
		t.Fatalf("first page: %+v, want a truncated page", first)
	}
	return pc, first
}

func pageOf(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference, version string, max int32) *types.UpdateSet {
	t.Helper()
	r, err := methods.WaitForUpdatesEx(context.Background(), c, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(10), MaxObjectUpdates: max}})
	if err != nil {
		t.Fatalf("wait at %q: %v", version, err)
	}
	return r.Returnval
}

func isTruncated(set *types.UpdateSet) bool {
	return set != nil && set.Truncated != nil && *set.Truncated
}

func addObjects(seen map[types.ManagedObjectReference]bool, set *types.UpdateSet) {
	if set == nil {
		return
	}
	for _, f := range set.FilterSet {
		for _, o := range f.ObjectSet {
			seen[o.Obj] = true
		}
	}
}

// A wait that was queued for the collector's round when its session logged
// out takes no page: it answers RequestCanceled, the fault the API gives for
// a session closed after the call was received.
func TestQueuedWaitOfEndedSessionTakesNoPage(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	reader, _ := secondSession(t, p.env)
	q := &pagingEnv{env: &env{t: t, sim: p.sim, srv: p.srv, client: reader}, vms: p.vms}
	pc, first := pendingPage(t, q)
	var armed atomic.Bool
	armed.Store(true)
	held, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(simulator.SetWaitRoundHook(func(context.Context, bool) {
		if armed.CompareAndSwap(true, false) {
			close(held)
			<-release
		}
	}))
	type answer struct {
		set *types.UpdateSet
		err error
	}
	done := make(chan answer, 1)
	go func() {
		r, err := methods.WaitForUpdatesEx(ctx, reader, &types.WaitForUpdatesEx{This: pc, Version: first.Version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(10), MaxObjectUpdates: 10}})
		if err != nil {
			done <- answer{err: err}
			return
		}
		done <- answer{set: r.Returnval}
	}()
	<-held
	if err := session.NewManager(reader).Logout(ctx); err != nil {
		t.Fatal(err)
	}
	close(release)
	a := <-done
	if !isFault[types.RequestCanceled](a.err) {
		n := map[types.ManagedObjectReference]bool{}
		addObjects(n, a.set)
		t.Fatalf("the queued wait of a logged-out session: got %d objects (err %v), want RequestCanceled", len(n), a.err)
	}
}

// Two incremental waits on one collector from the same version, when a new
// filter brings a set of many pages: the page the first answer leaves
// pending is for the call that continues it. The first caller follows its
// own versions to every VM, the other wait takes none of its pages, and a
// page version once used is InvalidCollectorVersion.
func TestPendingPageStaysWithItsSet(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	created, err := methods.CreatePropertyCollector(ctx, p.client, &types.CreatePropertyCollector{This: p.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := created.Returnval
	createFilter(t, p.client, pc, types.PropertyFilterSpec{ObjectSet: []types.ObjectSpec{{Obj: p.client.ServiceContent.RootFolder}},
		PropSet: []types.PropertySpec{{Type: "Folder", PathSet: []string{"name"}}}})
	start := pageOf(t, p.client, pc, "", 10)
	if start == nil || isTruncated(start) {
		t.Fatalf("snapshot: %+v", start)
	}
	type answer struct {
		set *types.UpdateSet
		err error
	}
	answers := make(chan answer, 2)
	for i := 0; i < 2; i++ {
		go func() {
			r, err := methods.WaitForUpdatesEx(ctx, p.client, &types.WaitForUpdatesEx{This: pc, Version: start.Version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(3), MaxObjectUpdates: 10}})
			if err != nil {
				answers <- answer{err: err}
				return
			}
			answers <- answer{set: r.Returnval}
		}()
	}
	time.Sleep(200 * time.Millisecond) // both are waiting
	createFilter(t, p.client, pc, vmNameSpec(throughContainerView(vmContainerView(t, p.client))))
	a := <-answers
	if a.err != nil || !isTruncated(a.set) {
		t.Fatalf("first answer: %+v (err %v), want a truncated page", a.set, a.err)
	}
	seen := map[types.ManagedObjectReference]bool{}
	addObjects(seen, a.set)
	time.Sleep(100 * time.Millisecond) // the first caller reads its page
	set, used := a.set, []string{}
	for isTruncated(set) {
		used = append(used, set.Version)
		set = pageOf(t, p.client, pc, set.Version, 10)
		addObjects(seen, set)
	}
	if len(seen) != len(p.vms) {
		t.Fatalf("the first caller followed its versions to %d of %d VMs", len(seen), len(p.vms))
	}
	b := <-answers
	if b.err != nil {
		t.Fatalf("the other wait: %v", b.err)
	}
	other := map[types.ManagedObjectReference]bool{}
	addObjects(other, b.set)
	if len(other) != 0 {
		t.Fatalf("the other wait took %d objects of the first caller's set", len(other))
	}
	for _, version := range used {
		_, err := methods.WaitForUpdatesEx(ctx, p.client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}})
		if !isFault[types.InvalidCollectorVersion](err) {
			t.Fatalf("wait at page version %q: err %v, want InvalidCollectorVersion", version, err)
		}
	}
}
