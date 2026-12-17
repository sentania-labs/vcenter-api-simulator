package sim_test

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// Tests for the collector findings of the v0.7.1 correctness audit.

func createFilter(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference, spec types.PropertyFilterSpec) types.ManagedObjectReference {
	t.Helper()
	f, err := methods.CreateFilter(context.Background(), c, &types.CreateFilter{This: pc, Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

func vmNameSpec(objects ...types.ObjectSpec) types.PropertyFilterSpec {
	return types.PropertyFilterSpec{PropSet: []types.PropertySpec{{Type: "VirtualMachine", PathSet: []string{"name"}}}, ObjectSet: objects}
}

func throughListView(view types.ManagedObjectReference) types.ObjectSpec {
	return types.ObjectSpec{Obj: view, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ListView", Path: "view"}}}
}

func wantKinds(t *testing.T, label string, got map[types.ManagedObjectReference][]types.ObjectUpdateKind, obj types.ManagedObjectReference, want ...types.ObjectUpdateKind) {
	t.Helper()
	kinds := got[obj]
	if len(kinds) != len(want) {
		t.Fatalf("%s: %s got %v, want %v (all: %v)", label, obj, kinds, want, got)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("%s: %s got %v, want %v", label, obj, kinds, want)
		}
	}
}

// #79: a ListView filter created after the collector's first snapshot is
// collected by the next wait, with no other change needed, and then follows
// its members.
func TestNewListViewFilterIsCollected(t *testing.T) {
	e := start(t, "audit-new-filter")
	pc := e.client.ServiceContent.PropertyCollector
	a, b := e.cl().VMs[0], e.cl().VMs[1]
	view, err := methods.CreateListView(context.Background(), e.client, &types.CreateListView{This: *e.client.ServiceContent.ViewManager, Obj: []types.ManagedObjectReference{b}})
	if err != nil {
		t.Fatal(err)
	}
	createFilter(t, e.client, pc, vmNameSpec(types.ObjectSpec{Obj: a}))
	version, got := waitOnce(t, e.client, pc, "")
	wantKinds(t, "snapshot", got, a, types.ObjectUpdateKindEnter)

	createFilter(t, e.client, pc, vmNameSpec(throughListView(view.Returnval)))
	version, got = waitOnce(t, e.client, pc, version)
	wantKinds(t, "new filter", got, b, types.ObjectUpdateKindEnter)
	if len(got) != 1 {
		t.Fatalf("new filter: got %v, want only %s", got, b)
	}

	rename(t, e.client, b, "audit-renamed")
	_, got = waitOnce(t, e.client, pc, version)
	wantKinds(t, "rename", got, b, types.ObjectUpdateKindModify)
}

// #78: every session has its own instance of the default collector under one
// reference. Each keeps receiving changes whichever of them synchronized
// last, and a session's listener goes with its logout.
func TestDefaultCollectorsListenPerSession(t *testing.T) {
	e := start(t, "audit-two-sessions")
	listeners := sim.HandlerCount(e.sim)
	other, _ := secondSession(t, e)
	pc := e.client.ServiceContent.PropertyCollector
	vms := e.cl().VMs[:4]
	var objects []types.ObjectSpec
	for _, vm := range vms {
		objects = append(objects, types.ObjectSpec{Obj: vm})
	}
	clients := []*vim25.Client{e.client, other}
	versions := make([]string, len(clients))
	snapshot := func(i int) {
		t.Helper()
		version, got := waitOnce(t, clients[i], pc, "")
		for _, vm := range vms {
			wantKinds(t, "snapshot", got, vm, types.ObjectUpdateKindEnter)
		}
		versions[i] = version
	}
	renamed := 0
	bothSeeRename := func(label string) {
		t.Helper()
		renamed++
		rename(t, e.client, vms[0], "audit-two-"+string(rune('a'+renamed)))
		for i, c := range clients {
			version, got := waitOnce(t, c, pc, versions[i])
			wantKinds(t, label+", session "+string(rune('A'+i)), got, vms[0], types.ObjectUpdateKindModify)
			versions[i] = version
		}
	}
	for i, c := range clients {
		createFilter(t, c, pc, vmNameSpec(objects...))
		snapshot(i)
	}
	bothSeeRename("after both snapshots")
	snapshot(0)
	bothSeeRename("after A resynchronized")
	snapshot(1)
	bothSeeRename("after B resynchronized")
	snapshot(0)
	bothSeeRename("after A resynchronized again")

	if err := session.NewManager(other).Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	rename(t, e.client, vms[0], "audit-two-last")
	_, got := waitOnce(t, e.client, pc, versions[0])
	wantKinds(t, "after B logged out", got, vms[0], types.ObjectUpdateKindModify)
	if err := session.NewManager(e.client).Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := sim.HandlerCount(e.sim); n > listeners {
		t.Fatalf("%d update listeners after both sessions logged out, want the %d from before", n, listeners)
	}
}

// #85: concurrent continuations of one paged snapshot are each answered, and
// together deliver every object exactly once.
func TestConcurrentContinuationsShareNoPage(t *testing.T) {
	e := start(t, "audit-continuations")
	ctx := context.Background()
	created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := created.Returnval
	vms := e.cl().VMs[:4]
	var objects []types.ObjectSpec
	for _, vm := range vms {
		objects = append(objects, types.ObjectSpec{Obj: vm})
	}
	createFilter(t, e.client, pc, vmNameSpec(objects...))
	one := &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0), MaxObjectUpdates: 1}
	first, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Options: one})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	entered := map[types.ManagedObjectReference]int{}
	count := func(set *types.UpdateSet) {
		if set == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, f := range set.FilterSet {
			for _, o := range f.ObjectSet {
				if len(f.ObjectSet) != 1 {
					t.Errorf("a page holds %d objects, want 1", len(f.ObjectSet))
				}
				entered[o.Obj]++
			}
		}
	}
	count(first.Returnval)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: first.Returnval.Version, Options: one})
			if err != nil {
				t.Errorf("continuation %d: %v", i, err)
				return
			}
			count(r.Returnval)
		})
	}
	wg.Wait()
	for _, vm := range vms {
		if entered[vm] != 1 {
			t.Errorf("%s entered %d times, want once (all: %v)", vm, entered[vm], entered)
		}
	}
}

// #67: first waits at once on one collector are both answered with the
// snapshot, and the collector still follows changes afterwards.
func TestConcurrentFirstWaits(t *testing.T) {
	e := start(t, "audit-first-waits")
	pc := e.client.ServiceContent.PropertyCollector
	vm := e.cl().VMs[0]
	createFilter(t, e.client, pc, vmNameSpec(types.ObjectSpec{Obj: vm}))
	for round := 0; round < 10; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Go(func() {
				r, err := methods.WaitForUpdatesEx(context.Background(), e.client, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(2)}})
				if err != nil {
					t.Errorf("first wait %d: %v", i, err)
					return
				}
				if r.Returnval == nil || len(r.Returnval.FilterSet) != 1 || len(r.Returnval.FilterSet[0].ObjectSet) != 1 || r.Returnval.FilterSet[0].ObjectSet[0].Kind != types.ObjectUpdateKindEnter {
					t.Errorf("first wait %d: got %+v, want one enter", i, r.Returnval)
				}
			})
		}
		wg.Wait()
		rename(t, e.client, vm, "audit-first-"+string(rune('a'+round)))
		_, got := waitOnce(t, e.client, pc, "1")
		wantKinds(t, "after concurrent first waits", got, vm, types.ObjectUpdateKindModify)
	}
}

// #101: a set that fills its last page exactly ends there. No page says
// truncated unless objects remain, and no page is empty, also when the
// boundary falls between two filters.
func TestFullLastPageEndsTheSet(t *testing.T) {
	e := start(t, "audit-full-page")
	ctx := context.Background()
	vms := e.cl().VMs[:4]
	spec := func(refs ...types.ManagedObjectReference) types.PropertyFilterSpec {
		var objects []types.ObjectSpec
		for _, ref := range refs {
			objects = append(objects, types.ObjectSpec{Obj: ref})
		}
		return vmNameSpec(objects...)
	}
	for _, tc := range []struct {
		name    string
		filters []types.PropertyFilterSpec
		max     int32
		pages   []int // objects on each page
	}{
		{"one page", []types.PropertyFilterSpec{spec(vms...)}, 4, []int{4}},
		{"two pages", []types.PropertyFilterSpec{spec(vms...)}, 2, []int{2, 2}},
		{"not a multiple", []types.PropertyFilterSpec{spec(vms...)}, 3, []int{3, 1}},
		{"two filters, one page", []types.PropertyFilterSpec{spec(vms[:2]...), spec(vms[2:]...)}, 4, []int{4}},
		{"two filters, boundary between them", []types.PropertyFilterSpec{spec(vms[:2]...), spec(vms[2:]...)}, 2, []int{2, 2}},
		{"two filters, boundary inside the second", []types.PropertyFilterSpec{spec(vms[:1]...), spec(vms[1:]...)}, 2, []int{2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
			if err != nil {
				t.Fatal(err)
			}
			pc := created.Returnval
			for _, f := range tc.filters {
				createFilter(t, e.client, pc, f)
			}
			version := ""
			entered := map[types.ManagedObjectReference]int{}
			for i, want := range tc.pages {
				r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(1), MaxObjectUpdates: tc.max}})
				if err != nil {
					t.Fatal(err)
				}
				set := r.Returnval
				if set == nil {
					t.Fatalf("page %d: no returnval", i+1)
				}
				n := 0
				for _, f := range set.FilterSet {
					if len(f.ObjectSet) == 0 {
						t.Errorf("page %d: an empty update for filter %s", i+1, f.Filter)
					}
					for _, o := range f.ObjectSet {
						entered[o.Obj]++
						n++
					}
				}
				last := i == len(tc.pages)-1
				if truncated := set.Truncated != nil && *set.Truncated; n != want || truncated == last {
					t.Fatalf("page %d: %d objects, truncated %v, version %q; want %d objects, truncated %v", i+1, n, truncated, set.Version, want, !last)
				}
				version = set.Version
			}
			if version != "1" {
				t.Errorf("the set ended at version %q, want \"1\"", version)
			}
			for _, vm := range vms {
				if entered[vm] != 1 {
					t.Errorf("%s entered %d times, want once", vm, entered[vm])
				}
			}
			// Nothing is left: the next wait is idle.
			r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0), MaxObjectUpdates: tc.max}})
			if err != nil || r.Returnval != nil {
				t.Fatalf("after the set: got %+v (err %v), want no returnval", r.Returnval, err)
			}
		})
	}
}

// firstPage starts a retrieval of four VM names one object at a time and
// returns its continuation token.
func firstPage(t *testing.T, e *env, c *vim25.Client) string {
	t.Helper()
	var objects []types.ObjectSpec
	for _, vm := range e.cl().VMs[:4] {
		objects = append(objects, types.ObjectSpec{Obj: vm})
	}
	r, err := methods.RetrievePropertiesEx(context.Background(), c, &types.RetrievePropertiesEx{This: c.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{vmNameSpec(objects...)}, Options: types.RetrieveOptions{MaxObjects: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Returnval == nil || len(r.Returnval.Objects) != 1 || r.Returnval.Token == "" {
		t.Fatalf("first page: got %+v, want one object and a token", r.Returnval)
	}
	return r.Returnval.Token
}

func continueRetrieval(c *vim25.Client, token string) (*types.RetrieveResult, error) {
	r, err := methods.ContinueRetrievePropertiesEx(context.Background(), c, &types.ContinueRetrievePropertiesEx{This: c.ServiceContent.PropertyCollector, Token: token})
	if err != nil {
		return nil, err
	}
	return &r.Returnval, nil
}

func wantNoPage(t *testing.T, label string, c *vim25.Client, token string) {
	t.Helper()
	r, err := continueRetrieval(c, token)
	if !isFault[types.InvalidPropertyFault](err) {
		t.Fatalf("%s: got %+v (err %v), want an InvalidPropertyFault fault", label, r, err)
	}
}

// #89: a continuation token belongs to the session and collector that got
// it. It ends when it is cancelled, when its session ends, when it has not
// been used for the token lifetime, and when the collector holds too many.
func TestRetrievalTokensAreScoped(t *testing.T) {
	e := start(t, "audit-tokens")
	ctx := context.Background()
	pc := e.client.ServiceContent.PropertyCollector
	other, _ := secondSession(t, e)

	t.Run("cancel", func(t *testing.T) {
		token := firstPage(t, e, e.client)
		if _, err := methods.CancelRetrievePropertiesEx(ctx, e.client, &types.CancelRetrievePropertiesEx{This: pc, Token: token}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		wantNoPage(t, "after cancel", e.client, token)
		if _, err := methods.CancelRetrievePropertiesEx(ctx, e.client, &types.CancelRetrievePropertiesEx{This: pc, Token: token}); !isFault[types.InvalidPropertyFault](err) {
			t.Fatalf("second cancel: err %v, want an InvalidPropertyFault fault", err)
		}
	})
	t.Run("another session", func(t *testing.T) {
		token := firstPage(t, e, e.client)
		wantNoPage(t, "another session", other, token)
		if _, err := methods.CancelRetrievePropertiesEx(ctx, other, &types.CancelRetrievePropertiesEx{This: pc, Token: token}); !isFault[types.InvalidPropertyFault](err) {
			t.Fatalf("another session's cancel: err %v, want an InvalidPropertyFault fault", err)
		}
		// Its owner still follows it to the end, a new token on each page.
		objects := 1
		for token != "" {
			r, err := continueRetrieval(e.client, token)
			if err != nil {
				t.Fatalf("the owner's continuation: %v", err)
			}
			objects += len(r.Objects)
			token = r.Token
		}
		if objects != 4 {
			t.Fatalf("the retrieval returned %d objects, want 4", objects)
		}
	})
	t.Run("another collector", func(t *testing.T) {
		token := firstPage(t, e, e.client)
		created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: pc})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := methods.ContinueRetrievePropertiesEx(ctx, e.client, &types.ContinueRetrievePropertiesEx{This: created.Returnval, Token: token}); !isFault[types.InvalidPropertyFault](err) {
			t.Fatalf("another collector: err %v, want an InvalidPropertyFault fault", err)
		}
	})
	t.Run("too many", func(t *testing.T) {
		oldest := firstPage(t, e, e.client)
		var newest string
		for i := 0; i < simulator.RetrieveTokenLimit; i++ {
			newest = firstPage(t, e, e.client)
		}
		wantNoPage(t, "the oldest of too many", e.client, oldest)
		if _, err := continueRetrieval(e.client, newest); err != nil {
			t.Fatalf("the newest token: %v", err)
		}
	})
	t.Run("lifetime", func(t *testing.T) {
		t.Cleanup(simulator.SetRetrieveTokenLifetime(50 * time.Millisecond))
		token := firstPage(t, e, e.client)
		time.Sleep(150 * time.Millisecond)
		wantNoPage(t, "after its lifetime", e.client, token)
	})
	t.Run("logout", func(t *testing.T) {
		token := firstPage(t, e, e.client)
		if err := session.NewManager(e.client).Logout(ctx); err != nil {
			t.Fatal(err)
		}
		wantNoPage(t, "after its session logged out", other, token)
	})
}

// vendoredWaits counts the goroutines inside vcsim's wait.
func vendoredWaits() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "simulator.(*PropertyCollector).WaitForUpdatesEx(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// #88: an incremental wait ends with its request, its session and the
// simulator, instead of running on until a change it can never deliver.
func TestIncrementalWaitEndsWithItsOwner(t *testing.T) {
	// outstanding starts a legacy wait (no timeout) at the version after a
	// snapshot and returns once it is inside vcsim's wait.
	outstanding := func(t *testing.T, ctx context.Context, e *env) <-chan error {
		t.Helper()
		pc := e.client.ServiceContent.PropertyCollector
		createFilter(t, e.client, pc, vmNameSpec(types.ObjectSpec{Obj: e.cl().VMs[0]}))
		version, _ := waitOnce(t, e.client, pc, "")
		before := vendoredWaits()
		done := make(chan error, 1)
		go func() {
			_, err := methods.WaitForUpdates(ctx, e.client, &types.WaitForUpdates{This: pc, Version: version})
			done <- err
		}()
		for deadline := time.Now().Add(2 * time.Second); vendoredWaits() <= before; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the wait did not start")
			}
		}
		return done
	}
	answer := func(t *testing.T, done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("the wait is still outstanding after 2 s")
			return nil
		}
	}
	noWaitLeft := func(t *testing.T, before int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); vendoredWaits() > before; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d waits still run in vcsim, want %d", vendoredWaits(), before)
			}
		}
	}

	t.Run("disconnect", func(t *testing.T) {
		e := start(t, "audit-wait-disconnect")
		before := vendoredWaits()
		ctx, disconnect := context.WithCancel(context.Background())
		done := outstanding(t, ctx, e)
		disconnect()
		if err := answer(t, done); err == nil {
			t.Fatal("the disconnected client got an answer")
		}
		noWaitLeft(t, before)
	})
	t.Run("logout", func(t *testing.T) {
		e := start(t, "audit-wait-logout")
		before := vendoredWaits()
		done := outstanding(t, context.Background(), e)
		if err := session.NewManager(e.client).Logout(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := answer(t, done); !isFault[types.NotAuthenticated](err) {
			t.Fatalf("the wait of a logged-out session: err %v, want NotAuthenticated", err)
		}
		noWaitLeft(t, before)
	})
	t.Run("disconnect then logout", func(t *testing.T) {
		e := start(t, "audit-wait-both")
		before := vendoredWaits()
		ctx, disconnect := context.WithCancel(context.Background())
		done := outstanding(t, ctx, e)
		disconnect()
		<-done
		if err := session.NewManager(e.client).Logout(context.Background()); err != nil {
			t.Fatal(err)
		}
		noWaitLeft(t, before)
	})
	t.Run("shutdown", func(t *testing.T) {
		e := start(t, "audit-wait-shutdown")
		before := vendoredWaits()
		done := outstanding(t, context.Background(), e)
		closed := make(chan struct{})
		go func() { e.sim.Close(); close(closed) }()
		if err := answer(t, done); err != nil {
			t.Fatalf("the wait at shutdown: %v, want an answer with no update", err)
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("the simulator did not close")
		}
		noWaitLeft(t, before)
	})
}
