package sim_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// A real vCenter answers an empty-version WaitForUpdatesEx whose snapshot
// holds nothing (no filter, or filters that match nothing) by blocking for
// maxWaitSeconds and then sending a response without returnval. Answering at
// once with a bare version made VMware's Java client re-ask in a tight loop.
// The simulator parks such a wait for at most a cap (30 s; shortened here).

type waitResult struct {
	update  *types.UpdateSet
	err     error
	elapsed time.Duration
}

func waitEx(ctx context.Context, c *vim25.Client, pc types.ManagedObjectReference, version string, maxWait *int32) <-chan waitResult {
	out := make(chan waitResult, 1)
	go func() {
		start := time.Now()
		req := &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: maxWait, MaxObjectUpdates: 50}}
		res, err := methods.WaitForUpdatesEx(ctx, c, req)
		r := waitResult{err: err, elapsed: time.Since(start)}
		if err == nil {
			r.update = res.Returnval
		}
		out <- r
	}()
	return out
}

func receive(t *testing.T, ch <-chan waitResult, within time.Duration) waitResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(within):
		t.Fatalf("wait did not answer within %v", within)
		return waitResult{}
	}
}

func stillBlocked(t *testing.T, ch <-chan waitResult, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("wait answered after %v instead of blocking: %+v", r.elapsed, r)
	case <-time.After(d):
	}
}

func isFault[T any](err error) bool {
	if err == nil || !soap.IsSoapFault(err) {
		return false
	}
	_, ok := soap.ToSoapFault(err).VimFault().(T)
	return ok
}

// emptyViewFilter makes a filter that is valid but matches no object: a
// container view over a type the inventory does not have.
func emptyViewFilter(t *testing.T, e *env, pc types.ManagedObjectReference) types.ManagedObjectReference {
	t.Helper()
	ctx := context.Background()
	v, err := methods.CreateContainerView(ctx, e.client, &types.CreateContainerView{This: *e.client.ServiceContent.ViewManager, Container: e.client.ServiceContent.RootFolder, Type: []string{"VirtualApp"}, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	f, err := methods.CreateFilter(ctx, e.client, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "VirtualApp", PathSet: []string{"name"}}},
		ObjectSet: []types.ObjectSpec{{Obj: v.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

func clusterFilter(t *testing.T, e *env, c *vim25.Client, pc types.ManagedObjectReference) types.ManagedObjectReference {
	t.Helper()
	f, err := methods.CreateFilter(context.Background(), c, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{PropSet: []types.PropertySpec{{Type: "ClusterComputeResource", PathSet: []string{"name"}}}, ObjectSet: []types.ObjectSpec{{Obj: e.cl().Ref}}}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

// secondSession opens another session on the same simulator and returns its
// client and session key.
func secondSession(t *testing.T, e *env) (*vim25.Client, string) {
	t.Helper()
	other := &env{t: t, sim: e.sim, srv: e.srv}
	if err := other.login("user", "pass"); err != nil {
		t.Fatal(err)
	}
	return other.client, other.cookie
}

const testCap = 300 * time.Millisecond

func shortCap(t *testing.T) {
	t.Cleanup(sim.SetEmptyWaitCap(testCap))
}

func wantEmptyAfterCap(t *testing.T, r waitResult) {
	t.Helper()
	if r.err != nil || r.update != nil {
		t.Fatalf("got %+v (err %v), want no returnval", r.update, r.err)
	}
	if r.elapsed < testCap-20*time.Millisecond || r.elapsed > testCap+700*time.Millisecond {
		t.Fatalf("answered after %v, want about the %v cap", r.elapsed, testCap)
	}
}

func TestEmptySnapshotWaitBlocks(t *testing.T) {
	shortCap(t)
	e := start(t, "wait-empty")
	pc := e.client.ServiceContent.PropertyCollector
	ctx := context.Background()

	t.Run("NoFilter", func(t *testing.T) {
		wantEmptyAfterCap(t, receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(600)), 5*time.Second))
	})

	t.Run("NoFilterRawResponse", func(t *testing.T) {
		body := `<?xml version='1.0' encoding='UTF-8'?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><version></version><options><maxWaitSeconds>600</maxWaitSeconds><maxObjectUpdates>50</maxObjectUpdates></options></WaitForUpdatesEx></soapenv:Body></soapenv:Envelope>`
		r, _ := http.NewRequest("POST", e.srv.URL+"/sdk", strings.NewReader(body))
		r.Header.Set("Content-Type", "text/xml; charset=utf-8")
		r.Header.Set("SOAPAction", "urn:vim25/9.0.0.0")
		r.AddCookie(&http.Cookie{Name: soap.SessionCookieName, Value: e.cookie})
		start := time.Now()
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || !strings.Contains(string(b), `<WaitForUpdatesExResponse xmlns="urn:vim25"></WaitForUpdatesExResponse>`) {
			t.Fatalf("%d %s", res.StatusCode, b)
		}
		if time.Since(start) < testCap-20*time.Millisecond {
			t.Fatalf("answered after %v", time.Since(start))
		}
	})

	t.Run("FilterMatchingNothing", func(t *testing.T) {
		c, _ := secondSession(t, e)
		pc := c.ServiceContent.PropertyCollector
		emptyViewFilter(t, &env{t: t, sim: e.sim, srv: e.srv, client: c}, pc)
		wantEmptyAfterCap(t, receive(t, waitEx(ctx, c, pc, "", types.NewInt32(600)), 5*time.Second))
	})

	t.Run("MaxWaitZero", func(t *testing.T) {
		r := receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(0)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed > 200*time.Millisecond {
			t.Fatalf("got %+v after %v (err %v), want no returnval at once", r.update, r.elapsed, r.err)
		}
	})

	t.Run("NoMaxWait", func(t *testing.T) {
		ch := make(chan waitResult, 1)
		go func() {
			start := time.Now()
			res, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc})
			r := waitResult{err: err, elapsed: time.Since(start)}
			if err == nil {
				r.update = res.Returnval
			}
			ch <- r
		}()
		wantEmptyAfterCap(t, receive(t, ch, 5*time.Second))
	})

	// maxWaitSeconds below the cap ends the wait first.
	t.Run("MaxWaitBelowCap", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		r := receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(1)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed < 980*time.Millisecond || r.elapsed > 2*time.Second {
			t.Fatalf("got %+v after %v (err %v), want no returnval after 1 s", r.update, r.elapsed, r.err)
		}
	})

	// WaitForUpdates has no empty answer: at the cap it answers the bare
	// version vcsim always gave.
	t.Run("LegacyWaitForUpdates", func(t *testing.T) {
		begin := time.Now()
		res, err := methods.WaitForUpdates(ctx, e.client, &types.WaitForUpdates{This: pc})
		if err != nil || res.Returnval.Version == "" || len(res.Returnval.FilterSet) != 0 {
			t.Fatalf("got %+v (err %v)", res, err)
		}
		if time.Since(begin) < testCap-20*time.Millisecond {
			t.Fatalf("answered after %v", time.Since(begin))
		}
	})

	t.Run("LegacyCancel", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		ch := make(chan error, 1)
		go func() {
			_, err := methods.WaitForUpdates(ctx, e.client, &types.WaitForUpdates{This: pc})
			ch <- err
		}()
		time.Sleep(100 * time.Millisecond)
		if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-ch:
			if !isFault[types.RequestCanceled](err) {
				t.Fatalf("got %v, want RequestCanceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancel did not end the wait")
		}
	})
}

// Waits with something to report still answer at once, as before.
func TestSnapshotWithDataAnswersAtOnce(t *testing.T) {
	e := start(t, "wait-data")
	pc := e.client.ServiceContent.PropertyCollector
	f := clusterFilter(t, e, e.client, pc)
	r := receive(t, waitEx(context.Background(), e.client, pc, "", types.NewInt32(5)), 2*time.Second)
	if r.err != nil || r.update == nil || r.update.Version == "" || len(r.update.FilterSet) != 1 || r.update.FilterSet[0].Filter != f {
		t.Fatalf("got %+v (err %v)", r.update, r.err)
	}
	if r.elapsed > 500*time.Millisecond {
		t.Fatalf("answered after %v", r.elapsed)
	}
	// The incremental wait that follows still blocks for maxWaitSeconds.
	r = receive(t, waitEx(context.Background(), e.client, pc, r.update.Version, types.NewInt32(1)), 5*time.Second)
	if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
		t.Fatalf("incremental: %+v after %v (err %v)", r.update, r.elapsed, r.err)
	}
}

func TestEmptySnapshotWaitWakes(t *testing.T) {
	ctx := context.Background()
	long := types.NewInt32(600)

	t.Run("FilterCreated", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		e := start(t, "wait-filter")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 100*time.Millisecond)
		f := clusterFilter(t, e, e.client, pc)
		r := receive(t, ch, 2*time.Second)
		if r.err != nil || r.update == nil || r.update.Version == "" {
			t.Fatalf("got %+v (err %v), want the new filter's initial set", r.update, r.err)
		}
		if len(r.update.FilterSet) != 1 || r.update.FilterSet[0].Filter != f || len(r.update.FilterSet[0].ObjectSet) != 1 {
			t.Fatalf("filter set %+v", r.update.FilterSet)
		}
		o := r.update.FilterSet[0].ObjectSet[0]
		if o.Kind != types.ObjectUpdateKindEnter || o.Obj != e.cl().Ref || len(o.ChangeSet) != 1 || o.ChangeSet[0].Name != "name" {
			t.Fatalf("object %+v", o)
		}
		// The version it answered with continues incrementally.
		r = receive(t, waitEx(ctx, e.client, pc, r.update.Version, types.NewInt32(1)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
			t.Fatalf("incremental: %+v after %v (err %v)", r.update, r.elapsed, r.err)
		}
	})

	// The default collector has one reference for every session; a filter
	// in another session must not wake this one.
	t.Run("FilterInOtherSession", func(t *testing.T) {
		shortCap(t)
		e := start(t, "wait-other")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 50*time.Millisecond)
		c, _ := secondSession(t, e)
		clusterFilter(t, e, c, c.ServiceContent.PropertyCollector)
		wantEmptyAfterCap(t, receive(t, ch, 5*time.Second))
	})

	t.Run("CreateFilterThatMatchesNothing", func(t *testing.T) {
		shortCap(t)
		e := start(t, "wait-nothing")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 50*time.Millisecond)
		emptyViewFilter(t, e, pc)
		wantEmptyAfterCap(t, receive(t, ch, 5*time.Second))
	})

	t.Run("CancelWaitForUpdates", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		e := start(t, "wait-cancel")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 100*time.Millisecond)
		if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 2*time.Second); !isFault[types.RequestCanceled](r.err) {
			t.Fatalf("got %+v, want RequestCanceled", r)
		}
	})

	// A second first wait cancels the first, the resync rule of #33; each
	// is woken: the first by that cancel, the second by a new filter.
	t.Run("TwoWaitsOneCollector", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		e := start(t, "wait-two")
		pc := e.client.ServiceContent.PropertyCollector
		first := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, first, 100*time.Millisecond)
		second := waitEx(ctx, e.client, pc, "", long)
		if r := receive(t, first, 2*time.Second); !isFault[types.RequestCanceled](r.err) {
			t.Fatalf("first: got %+v, want RequestCanceled", r)
		}
		stillBlocked(t, second, 100*time.Millisecond)
		f := clusterFilter(t, e, e.client, pc)
		r := receive(t, second, 2*time.Second)
		if r.err != nil || r.update == nil || len(r.update.FilterSet) != 1 || r.update.FilterSet[0].Filter != f {
			t.Fatalf("second: got %+v (err %v)", r.update, r.err)
		}
	})

	t.Run("Logout", func(t *testing.T) {
		shortCap(t)
		e := start(t, "wait-logout")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 50*time.Millisecond)
		if err := session.NewManager(e.client).Logout(ctx); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 3*time.Second); !isFault[types.NotAuthenticated](r.err) {
			t.Fatalf("got %+v, want NotAuthenticated at the cap", r)
		}
	})

	t.Run("SimulatorClose", func(t *testing.T) {
		t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
		e := start(t, "wait-close")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 100*time.Millisecond)
		closed := make(chan struct{})
		begin := time.Now()
		go func() { e.sim.Close(); close(closed) }()
		receive(t, ch, 3*time.Second)
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("Close blocked behind the wait")
		}
		if time.Since(begin) > time.Second {
			t.Fatalf("Close took %v", time.Since(begin))
		}
	})
}

// reviewListFilter makes an empty ListView and a filter on it that the
// cluster's hosts do not match.
func reviewListFilter(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference) (types.ManagedObjectReference, types.ManagedObjectReference) {
	t.Helper()
	ctx := context.Background()
	v, err := methods.CreateListView(ctx, c, &types.CreateListView{This: *c.ServiceContent.ViewManager})
	if err != nil {
		t.Fatal(err)
	}
	f, err := methods.CreateFilter(ctx, c, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "ClusterComputeResource", PathSet: []string{"name"}}},
		ObjectSet: []types.ObjectSpec{{Obj: v.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ListView", Path: "view"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return v.Returnval, f.Returnval
}

// The review's race reproducer (review of 147cd20): a parked wait while
// views change, incremental waits run and filters come and go. Without
// -race it checks that the parked wait still answers. Under -race it
// reports a race inside vendored vcsim: an empty-version snapshot writes
// PropertyCollector.pending while a concurrent incremental wait reads it.
// main's own first-wait path races the same way with no parked wait
// involved (#58, PR 66), so it is skipped there until that is fixed.
func TestReviewConcurrentCollectorRace(t *testing.T) {
	if raceEnabled {
		t.Skip("pre-existing vcsim race on PropertyCollector.pending, also on main")
	}
	t.Cleanup(sim.SetEmptyWaitCap(2 * time.Second))
	e := start(t, "review-race")
	ctx := context.Background()
	pc := e.client.ServiceContent.PropertyCollector
	view, _ := reviewListFilter(t, e.client, pc)
	ch := waitEx(ctx, e.client, pc, "", types.NewInt32(2))
	stillBlocked(t, ch, 100*time.Millisecond)

	starts := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-starts
		for i := 0; i < 20; i++ {
			_, _ = methods.ModifyListView(ctx, e.client, &types.ModifyListView{
				This: view, Add: []types.ManagedObjectReference{e.cl().Hosts[0]},
			})
		}
	})
	wg.Go(func() {
		<-starts
		for i := 0; i < 15; i++ {
			_, _ = methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{
				This: pc, Version: "-", Options: &types.WaitOptions{
					MaxWaitSeconds: types.NewInt32(0),
				},
			})
		}
	})
	wg.Go(func() {
		<-starts
		for i := 0; i < 20; i++ {
			f, err := methods.CreateFilter(ctx, e.client, &types.CreateFilter{
				This: pc,
				Spec: types.PropertyFilterSpec{
					PropSet:   []types.PropertySpec{{Type: "VirtualApp", PathSet: []string{"name"}}},
					ObjectSet: []types.ObjectSpec{{Obj: e.cl().Ref}},
				},
			})
			if err == nil {
				_, _ = methods.DestroyPropertyFilter(ctx, e.client, &types.DestroyPropertyFilter{This: f.Returnval})
			}
		}
	})
	close(starts)
	wg.Wait()
	_, _ = methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc})
	receive(t, ch, 3*time.Second)
}

// holdFilterWake parks the next filter wake at the hook until release is
// closed; reached is closed when a wait gets there.
func holdFilterWake(t *testing.T) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(sim.SetFilterWakeHook(func() {
		once.Do(func() { close(reached) })
		<-release
	}))
	return reached, release
}

func waitReached(t *testing.T, reached chan struct{}) {
	t.Helper()
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the wait did not take the filter wake")
	}
}

// A collector destroyed while its parked wait handles a filter wake must
// not be brought back: no new delegate, no update listener left behind.
func TestFilterWakeAfterDestroy(t *testing.T) {
	t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
	e := start(t, "wake-destroy")
	ctx := context.Background()
	created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := created.Returnval
	reached, release := holdFilterWake(t)
	ch := waitEx(ctx, e.client, pc, "", types.NewInt32(600))
	stillBlocked(t, ch, 100*time.Millisecond)
	clusterFilter(t, e, e.client, pc)
	waitReached(t, reached)
	if !sim.HandlerRegistered(e.sim, pc) {
		t.Fatal("the parked collector should be registered for updates")
	}
	if _, err := methods.DestroyPropertyCollector(ctx, e.client, &types.DestroyPropertyCollector{This: pc}); err != nil {
		t.Fatal(err)
	}
	close(release)
	r := receive(t, ch, 2*time.Second)
	if !isFault[types.ManagedObjectNotFound](r.err) {
		t.Fatalf("got %+v, want ManagedObjectNotFound", r)
	}
	if sim.HandlerRegistered(e.sim, pc) {
		t.Fatal("the destroyed collector is registered for updates again")
	}
}

// A cancel that lands while a parked wait handles a filter wake still ends
// it with RequestCanceled, whether from CancelWaitForUpdates or from a
// second first wait.
func TestFilterWakeKeepsCancel(t *testing.T) {
	for _, how := range []string{"CancelWaitForUpdates", "SecondFirstWait"} {
		t.Run(how, func(t *testing.T) {
			t.Cleanup(sim.SetEmptyWaitCap(10 * time.Second))
			e := start(t, "wake-cancel")
			ctx := context.Background()
			pc := e.client.ServiceContent.PropertyCollector
			reached, release := holdFilterWake(t)
			ch := waitEx(ctx, e.client, pc, "", types.NewInt32(600))
			stillBlocked(t, ch, 100*time.Millisecond)
			clusterFilter(t, e, e.client, pc)
			waitReached(t, reached)
			var second <-chan waitResult
			if how == "CancelWaitForUpdates" {
				if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
					t.Fatal(err)
				}
			} else {
				second = waitEx(ctx, e.client, pc, "", types.NewInt32(600))
				r := receive(t, second, 2*time.Second)
				if r.err != nil || r.update == nil || len(r.update.FilterSet) != 1 {
					t.Fatalf("second first wait: %+v (err %v)", r.update, r.err)
				}
			}
			close(release)
			if r := receive(t, ch, 2*time.Second); !isFault[types.RequestCanceled](r.err) {
				t.Fatalf("got %+v, want RequestCanceled", r)
			}
		})
	}
}

// A wait for changes that names no maxWaitSeconds, or a very long one, does
// not hold its request for as long as the client asks: at the ceiling it is
// answered without returnval, as when maxWaitSeconds runs out, and the client
// asks again with the same version.
func TestWaitForChangesHasACeiling(t *testing.T) {
	t.Cleanup(sim.SetWaitCeiling(time.Second))
	e := start(t, "wait-ceiling")
	ctx := context.Background()
	pc := e.client.ServiceContent.PropertyCollector
	clusterFilter(t, e, e.client, pc)
	first := receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(5)), 5*time.Second)
	if first.err != nil || first.update == nil {
		t.Fatalf("first wait: %+v", first)
	}
	// the failing case would leave a wait behind that Close waits for
	t.Cleanup(func() {
		_, _ = methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc})
	})
	for name, maxWait := range map[string]*int32{"no maxWaitSeconds": nil, "an hour": types.NewInt32(3600)} {
		r := receive(t, waitEx(ctx, e.client, pc, first.update.Version, maxWait), 4*time.Second)
		if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
			t.Errorf("%s: answered %+v after %v, want no returnval at the 1s ceiling", name, r, r.elapsed)
		}
	}
	// a shorter wait the client asked for is kept
	if r := receive(t, waitEx(ctx, e.client, pc, first.update.Version, types.NewInt32(0)), 4*time.Second); r.err != nil || r.update != nil || r.elapsed > 900*time.Millisecond {
		t.Errorf("maxWaitSeconds 0: answered %+v after %v, want at once", r, r.elapsed)
	}
	// WaitForUpdates has no empty answer: at the ceiling it repeats the version
	old, err := methods.WaitForUpdates(ctx, e.client, &types.WaitForUpdates{This: pc, Version: first.update.Version})
	if err != nil || old.Returnval.Version != first.update.Version || len(old.Returnval.FilterSet) != 0 {
		t.Errorf("WaitForUpdates at the ceiling: %+v, %v", old, err)
	}
}
