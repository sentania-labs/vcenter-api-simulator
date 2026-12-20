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

// #85: concurrent continuations of one page of a paged snapshot: one is
// answered, and the others are InvalidCollectorVersion, since a page version
// is single use. Following the answered page's versions delivers every
// object exactly once.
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
	var answered []*types.UpdateSet
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: first.Returnval.Version, Options: one})
			if err != nil {
				if !isFault[types.InvalidCollectorVersion](err) {
					t.Errorf("continuation %d: %v, want InvalidCollectorVersion", i, err)
				}
				return
			}
			count(r.Returnval)
			mu.Lock()
			answered = append(answered, r.Returnval)
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(answered) != 1 {
		t.Fatalf("%d continuations of one page were answered, want 1", len(answered))
	}
	for set := answered[0]; set != nil && set.Truncated != nil && *set.Truncated; {
		r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: set.Version, Options: one})
		if err != nil {
			t.Fatalf("continuing %q: %v", set.Version, err)
		}
		set = r.Returnval
		count(set)
	}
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
		if err := answer(t, done); !isFault[types.RequestCanceled](err) {
			t.Fatalf("the wait of a logged-out session: err %v, want RequestCanceled", err)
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

// Tests for the findings of the review of the collector fixes.

// serverWaitsEnd waits until no more than before waits run inside vcsim.
func serverWaitsEnd(t *testing.T, before int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); vendoredWaits() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d waits still run in vcsim, want %d", vendoredWaits(), before)
		}
	}
}

// A wait whose client has gone by the time it gets the collector's round
// takes no page: the next live wait gets it.
func TestEndedWaitTakesNoPage(t *testing.T) {
	ctx := context.Background()
	// holdNext holds the next wait that is about to queue for a round of
	// the given kind until that wait's context ends, and returns a channel
	// closed when the wait is held.
	holdNext := func(t *testing.T, first bool) <-chan struct{} {
		var once sync.Once
		held := make(chan struct{})
		t.Cleanup(simulator.SetWaitRoundHook(func(wait context.Context, f bool) {
			if f != first {
				return
			}
			mine := false
			once.Do(func() { mine = true })
			if mine {
				close(held)
				<-wait.Done()
			}
		}))
		return held
	}
	setup := func(t *testing.T, seed string) (*env, types.ManagedObjectReference, []types.ManagedObjectReference) {
		e := start(t, seed)
		created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
		if err != nil {
			t.Fatal(err)
		}
		vms := e.cl().VMs[:4]
		var objects []types.ObjectSpec
		for _, vm := range vms {
			objects = append(objects, types.ObjectSpec{Obj: vm})
		}
		createFilter(t, e.client, created.Returnval, vmNameSpec(objects...))
		return e, created.Returnval, vms
	}
	onePage := func(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference, version string) *types.UpdateSet {
		t.Helper()
		r, err := methods.WaitForUpdatesEx(ctx, c, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(1), MaxObjectUpdates: 1}})
		if err != nil {
			t.Fatal(err)
		}
		if r.Returnval == nil {
			t.Fatalf("the live wait at version %q got no page", version)
		}
		return r.Returnval
	}
	// gone starts a wait at version, lets it be held, disconnects its
	// client and returns once the server has finished it.
	gone := func(t *testing.T, e *env, pc types.ManagedObjectReference, version string, held <-chan struct{}, meanwhile func()) {
		t.Helper()
		before := vendoredWaits()
		waitCtx, disconnect := context.WithCancel(ctx)
		defer disconnect()
		done := make(chan struct{})
		go func() {
			defer close(done)
			methods.WaitForUpdatesEx(waitCtx, e.client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(30)}})
		}()
		select {
		case <-held:
		case <-time.After(3 * time.Second):
			t.Fatal("the wait did not reach its round")
		}
		meanwhile()
		disconnect()
		<-done
		serverWaitsEnd(t, before)
	}

	t.Run("a page pending when it arrives", func(t *testing.T) {
		e, pc, vms := setup(t, "review-gone-first")
		page := onePage(t, e.client, pc, "")
		entered := 1
		held := holdNext(t, true)
		gone(t, e, pc, page.Version, held, func() {})
		for page.Truncated != nil && *page.Truncated {
			page = onePage(t, e.client, pc, page.Version)
			entered += len(page.FilterSet[0].ObjectSet)
		}
		if entered != len(vms) {
			t.Fatalf("the live client got %d of the snapshot's %d objects", entered, len(vms))
		}
	})
	t.Run("a page left while it queued", func(t *testing.T) {
		e, pc, vms := setup(t, "review-gone-round")
		version, _ := waitOnce(t, e.client, pc, "")
		held := holdNext(t, false)
		var page *types.UpdateSet
		gone(t, e, pc, version, held, func() {
			rename(t, e.client, vms[0], "review-gone-a")
			rename(t, e.client, vms[1], "review-gone-b")
			page = onePage(t, e.client, pc, version)
			if page.Truncated == nil || !*page.Truncated {
				t.Fatalf("the first page of two renames is not truncated: %+v", page)
			}
		})
		rest := onePage(t, e.client, pc, page.Version)
		if len(rest.FilterSet) != 1 || len(rest.FilterSet[0].ObjectSet) != 1 || rest.FilterSet[0].ObjectSet[0].Obj == page.FilterSet[0].ObjectSet[0].Obj {
			t.Fatalf("the second page: got %+v, want the other renamed VM", rest)
		}
	})
}

// A filter that faults does not cost the other filters what the failed wait
// had collected: once the bad filter is gone, the same version gets it.
func TestFilterFaultLosesNoUpdate(t *testing.T) {
	e := start(t, "review-filter-fault")
	ctx := context.Background()
	pc := e.client.ServiceContent.PropertyCollector
	a, b, c := e.cl().VMs[0], e.cl().VMs[1], e.cl().VMs[2]
	createFilter(t, e.client, pc, vmNameSpec(types.ObjectSpec{Obj: a}))
	version, got := waitOnce(t, e.client, pc, "")
	wantKinds(t, "snapshot", got, a, types.ObjectUpdateKindEnter)

	createFilter(t, e.client, pc, vmNameSpec(types.ObjectSpec{Obj: b}))
	view, err := methods.CreateListView(ctx, e.client, &types.CreateListView{This: *e.client.ServiceContent.ViewManager, Obj: []types.ManagedObjectReference{c}})
	if err != nil {
		t.Fatal(err)
	}
	bad := createFilter(t, e.client, pc, vmNameSpec(throughListView(view.Returnval)))
	if _, err := methods.DestroyView(ctx, e.client, &types.DestroyView{This: view.Returnval}); err != nil {
		t.Fatal(err)
	}
	rename(t, e.client, a, "review-fault-renamed")
	opts := &types.WaitOptions{MaxWaitSeconds: types.NewInt32(2)}
	if r, err := methods.WaitForUpdatesEx(ctx, e.client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: opts}); !isFault[types.ManagedObjectNotFound](err) {
		t.Fatalf("with a filter over a destroyed view: got %+v (err %v), want ManagedObjectNotFound", r, err)
	}
	if _, err := methods.DestroyPropertyFilter(ctx, e.client, &types.DestroyPropertyFilter{This: bad}); err != nil {
		t.Fatal(err)
	}
	_, got = waitOnce(t, e.client, pc, version)
	wantKinds(t, "the healthy new filter", got, b, types.ObjectUpdateKindEnter)
	wantKinds(t, "the change before the fault", got, a, types.ObjectUpdateKindModify)
}

// A resync that was dispatched before its session logged out does not put
// the session's collector and filters back among the update listeners.
func TestResyncAfterLogoutListensToNothing(t *testing.T) {
	e := start(t, "review-resync-logout")
	listeners := sim.HandlerCount(e.sim)
	other, _ := secondSession(t, e)
	pc := other.ServiceContent.PropertyCollector
	createFilter(t, other, pc, vmNameSpec(types.ObjectSpec{Obj: e.cl().VMs[0]}))
	waitOnce(t, other, pc, "")
	if n := sim.HandlerCount(e.sim); n <= listeners {
		t.Fatalf("%d update listeners after a snapshot, want more than %d", n, listeners)
	}

	admitted, logout := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(sim.SetResyncHook(func() {
		once.Do(func() {
			close(admitted)
			<-logout
		})
	}))
	done := make(chan error, 1)
	go func() {
		_, err := methods.WaitForUpdatesEx(context.Background(), other, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(2)}})
		done <- err
	}()
	<-admitted
	if err := session.NewManager(e.client).TerminateSession(context.Background(), []string{sessionKey(t, other)}); err != nil {
		t.Fatal(err)
	}
	close(logout)
	if err := <-done; !isFault[types.RequestCanceled](err) {
		t.Errorf("the resync of an ended session: err %v, want RequestCanceled", err)
	}
	if n := sim.HandlerCount(e.sim); n != listeners {
		t.Fatalf("%d update listeners after the session ended, want the %d from before it", n, listeners)
	}
}

func sessionKey(t *testing.T, c *vim25.Client) string {
	t.Helper()
	s, err := session.NewManager(c).UserSession(context.Background())
	if err != nil || s == nil {
		t.Fatalf("session: %+v (err %v)", s, err)
	}
	return s.Key
}

// A terminated session's collectors and filters, the ones it created as
// well as its default collector, stop listening, as on logout.
func TestTerminatedSessionListensToNothing(t *testing.T) {
	e := start(t, "review-terminate")
	ctx := context.Background()
	listeners := sim.HandlerCount(e.sim)
	other, _ := secondSession(t, e)
	created, err := methods.CreatePropertyCollector(ctx, other, &types.CreatePropertyCollector{This: other.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	for _, pc := range []types.ManagedObjectReference{other.ServiceContent.PropertyCollector, created.Returnval} {
		createFilter(t, other, pc, vmNameSpec(types.ObjectSpec{Obj: e.cl().VMs[0]}))
		waitOnce(t, other, pc, "")
	}
	if err := session.NewManager(e.client).TerminateSession(ctx, []string{sessionKey(t, other)}); err != nil {
		t.Fatal(err)
	}
	if n := sim.HandlerCount(e.sim); n != listeners {
		t.Fatalf("%d update listeners after the session was terminated, want the %d from before it", n, listeners)
	}
}

// A read of a collector's filter property while its filters are created and
// destroyed sees a list of its own. Run with -race.
func TestFilterPropertyReadDuringChurn(t *testing.T) {
	e := start(t, "review-filter-read")
	ctx := context.Background()
	created, err := methods.CreatePropertyCollector(ctx, e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := created.Returnval
	spec := vmNameSpec(types.ObjectSpec{Obj: e.cl().VMs[0]})
	createFilter(t, e.client, pc, spec)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(stop)
		for i := 0; i < 150; i++ {
			f, err := methods.CreateFilter(ctx, e.client, &types.CreateFilter{This: pc, Spec: spec})
			if err != nil {
				t.Errorf("create: %v", err)
				return
			}
			if _, err := methods.DestroyPropertyFilter(ctx, e.client, &types.DestroyPropertyFilter{This: f.Returnval}); err != nil {
				t.Errorf("destroy: %v", err)
				return
			}
		}
	})
	for i := 0; i < 2; i++ {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				r, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{This: e.client.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{{
					PropSet:   []types.PropertySpec{{Type: "PropertyCollector", PathSet: []string{"filter"}}},
					ObjectSet: []types.ObjectSpec{{Obj: pc}},
				}}})
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				seen := map[types.ManagedObjectReference]bool{}
				for _, o := range r.Returnval.Objects {
					for _, p := range o.PropSet {
						for _, f := range p.Val.(types.ArrayOfManagedObjectReference).ManagedObjectReference {
							if seen[f] {
								t.Errorf("filter %s is listed twice", f)
							}
							seen[f] = true
						}
					}
				}
			}
		})
	}
	wg.Wait()
}

// A paged retrieval nobody continues is released when its token's lifetime
// ends, with no other call on its collector.
func TestAbandonedRetrievalIsReleased(t *testing.T) {
	t.Cleanup(simulator.SetRetrieveTokenLifetime(50 * time.Millisecond))
	e := start(t, "review-abandoned")
	var objects []types.ObjectSpec
	for _, vm := range e.cl().VMs[:4] {
		objects = append(objects, types.ObjectSpec{Obj: vm})
	}
	held := sim.AbandonedRetrieval(e.sim, vmNameSpec(objects...))
	if n := held(); n != 1 {
		t.Fatalf("the collector holds %d tokens after a paged retrieval, want 1", n)
	}
	for deadline := time.Now().Add(2 * time.Second); held() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the collector still holds %d tokens long after their lifetime", held())
		}
	}
}
