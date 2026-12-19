package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/life"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// The cases a review of the in-place path found: what a tool did before an
// edit, an edit that fails part way, what Activity numbers next, and what
// a tool watching or reading sees while and after an edit is made.

// sideBySide is two controllers built alike, one to be edited in place and
// one by a rebuild.
type sideBySide struct {
	a, b       *Controller
	ca, cb     *vim25.Client
	dirA, dirB string
	since      time.Time
	clk        *clock
	sc         func(*testing.T) *scenario.Scenario
}

func newSideBySide(t *testing.T, sc func(*testing.T) *scenario.Scenario) *sideBySide {
	t.Helper()
	s := &sideBySide{since: time.Now().Add(-time.Minute), clk: &clock{t: monday9}, dirA: t.TempDir(), dirB: t.TempDir(), sc: sc}
	s.a = newCtlAt(t, sc(t), s.dirA, "h", s.clk.now)
	s.b = newCtlAt(t, sc(t), s.dirB, "h", s.clk.now)
	s.ca, _ = dumpClient(t, s.a)
	s.cb, _ = dumpClient(t, s.b)
	return s
}

// edit makes the edit on a as the console does and on b by a rebuild, and
// reports whether a's was made in place.
func (s *sideBySide) edit(t *testing.T, run func(t *testing.T, c *Controller)) bool {
	t.Helper()
	wasA, wasB := s.a.applied().sim, s.b.applied().sim
	run(t, s.a)
	withRebuild(func() { run(t, s.b) })
	if s.b.applied().sim == wasB {
		t.Fatal("the rebuild path did not rebuild")
	}
	return s.a.applied().sim == wasA
}

// same requires a to read as b straight after the edit (but for the task
// history a rebuild starts again), and in full once that history has aged
// out; and a restart of a to read as a.
func (s *sideBySide) same(t *testing.T) {
	t.Helper()
	builds := []time.Time{s.clk.now()}
	compareDumps(t, "in place", withoutTaskHistory(dumpVC(t, s.a, s.since, builds...)), "rebuilt", withoutTaskHistory(dumpVC(t, s.b, s.since, builds...)))
	for i := 0; i < 11; i++ {
		s.clk.add(time.Minute)
		s.a.lifeStep()
		s.b.lifeStep()
	}
	da := dumpVC(t, s.a, s.since, builds...)
	compareDumps(t, "in place", da, "rebuilt", dumpVC(t, s.b, s.since, builds...))
	compareSaved(t, s.dirA, s.dirB)
	s.a.Close()
	r := newCtlAt(t, s.sc(t), s.dirA, "h", s.clk.now)
	compareDumps(t, "in place", da, "restarted", dumpVC(t, r, s.since, append(builds, s.clk.now())...))
}

func waitTask(t *testing.T, task *object.Task, err error) {
	t.Helper()
	if err == nil {
		err = task.Wait(context.Background())
	}
	if err != nil {
		t.Fatal(err)
	}
}

func clusterRefs(t *testing.T, c *Controller, key string) (cluster types.ManagedObjectReference, hosts []types.ManagedObjectReference) {
	t.Helper()
	for _, refs := range c.applied().sim.Clusters {
		if refs.Cluster.Key == key {
			return refs.Ref, refs.Hosts
		}
	}
	t.Fatalf("no cluster %s", key)
	return
}

// What a tool changed that a rebuild does not keep (a name, an alarm, a
// permission) cannot be kept by an edit made in place either, or the two
// would differ: such an edit is made by the rebuild. Before, a renamed VM
// made the next host edit panic.
func TestToolWritesARebuildDropsAreRebuilt(t *testing.T) {
	ctx := context.Background()
	addHosts := func(t *testing.T, c *Controller) {
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	}
	addCluster := func(t *testing.T, c *Controller) {
		must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 4, "vms": 2})
	}
	removeCluster := func(t *testing.T, c *Controller) {
		if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, c *Controller, client *vim25.Client)
		edit  func(t *testing.T, c *Controller)
	}{
		{"rename a VM of the edited cluster", func(t *testing.T, c *Controller, client *vim25.Client) {
			task, err := object.NewVirtualMachine(client, vmRef(t, c, "dc-01/cluster-01", "cluster-01-vm-001")).Rename(ctx, "renamed-by-a-tool")
			waitTask(t, task, err)
		}, addHosts},
		{"rename a VM of another cluster", func(t *testing.T, c *Controller, client *vim25.Client) {
			task, err := object.NewVirtualMachine(client, vmRef(t, c, "dc-01/cluster-02", "cluster-02-vm-001")).Rename(ctx, "renamed-by-a-tool")
			waitTask(t, task, err)
		}, addCluster},
		{"an alarm on the removed cluster", func(t *testing.T, c *Controller, client *vim25.Client) {
			cl, _ := clusterRefs(t, c, "dc-01/cluster-01")
			_, err := methods.CreateAlarm(ctx, client, &types.CreateAlarm{This: *client.ServiceContent.AlarmManager, Entity: cl, Spec: &types.AlarmSpec{
				Name: "a tool's alarm", Description: "set by a tool", Enabled: true,
				Expression: &types.OrAlarmExpression{Expression: []types.BaseAlarmExpression{&types.EventAlarmExpression{EventType: "Event", EventTypeId: "tool.event", ObjectType: "ClusterComputeResource", Status: types.ManagedEntityStatusRed}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
		}, removeCluster},
		{"a permission", func(t *testing.T, c *Controller, client *vim25.Client) {
			grantAll(t, c, client)
		}, addCluster},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSideBySide(t, pair)
			tc.write(t, s.a, s.ca)
			tc.write(t, s.b, s.cb)
			if s.edit(t, tc.edit) {
				t.Errorf("the edit was made in place after a tool's %s", tc.name)
			}
			s.same(t)
		})
	}
}

// A tool's completed power change is kept by an edit in place, by the
// rebuild and by a restart alike.
func TestToolPowerChangeIsKeptByEveryPath(t *testing.T) {
	ctx := context.Background()
	s := newSideBySide(t, pair)
	for _, side := range []struct {
		c      *Controller
		client *vim25.Client
	}{{s.a, s.ca}, {s.b, s.cb}} {
		vm := object.NewVirtualMachine(side.client, vmRef(t, side.c, "dc-01/cluster-01", "cluster-01-vm-001"))
		task, err := vm.PowerOff(ctx)
		waitTask(t, task, err)
		vm = object.NewVirtualMachine(side.client, vmRef(t, side.c, "dc-01/cluster-02", "cluster-02-vm-002"))
		task, err = vm.PowerOff(ctx)
		waitTask(t, task, err)
	}
	if !s.edit(t, func(t *testing.T, c *Controller) {
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	}) {
		t.Error("a power change is recorded, and the edit is to be made in place")
	}
	s.same(t)
}

// Removing hosts in place keeps the highest VM number the cluster has used
// in the running cluster too: Activity's next VM is 41, not 36.
func TestActivityNeverReusesANumberAfterHostsAreRemovedInPlace(t *testing.T) {
	clk := &clock{t: monday9}
	c := newCtlAt(t, lively(t), "", "h", clk.now)
	startActivity(t, c)
	key := c.applied().topo.Clusters()[0].Key
	was := c.applied().sim
	must(t, c, "remove-hosts", map[string]string{"cluster": key}, map[string]any{"pick": []string{"esx08"}})
	if c.applied().sim != was {
		t.Fatal("the hosts were not removed in place")
	}
	cl := c.applied().topo.Clusters()[0]
	if len(cl.LiveVMs()) != 35 || cl.VMHigh != 40 {
		t.Fatalf("after a host was removed: %d VMs, highest number ever used %d; want 35 and 40", len(cl.LiveVMs()), cl.VMHigh)
	}
	done, err := c.ActivityDoNow(key, life.Adds, true)
	if err != nil || !strings.Contains(done.Done, "cluster-01-vm-041") {
		t.Errorf("the next VM: %+v, %v; want cluster-01-vm-041", done, err)
	}
}

// obstruct puts a file where the next added cluster's datastore directory
// goes, so that making it in place fails part way, after the cluster has
// joined the inventory.
func obstruct(t *testing.T, c *Controller, next string) {
	t.Helper()
	refs := c.applied().sim.Clusters[0]
	ds, ok := c.applied().sim.Get(refs.Datastore).(*simulator.Datastore)
	if !ok {
		t.Fatal("no datastore")
	}
	dir := ds.Info.GetDatastoreInfo().Url
	base := filepath.Base(dir)
	if !strings.Contains(base, refs.Cluster.Name) {
		t.Fatalf("datastore directory %s does not name its cluster %s", base, refs.Cluster.Name)
	}
	path := filepath.Join(filepath.Dir(dir), strings.Replace(base, refs.Cluster.Name, next, 1))
	if err := os.WriteFile(path, []byte("in the way"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func addOneCluster(c *Controller) error {
	form, err := c.TaskForm("add-cluster", nil, Caller{Host: "console.test:9090"})
	if err != nil {
		return err
	}
	form.Values["count"], form.Values["hosts"], form.Values["vms"] = 1, 4, 2
	b, _ := json.Marshal(form.Values)
	r, err := c.TaskRun("add-cluster", b, nil, true, Caller{Host: "console.test:9090"})
	if err != nil {
		return err
	}
	if r.Outcome == nil {
		return errors.New("the change was not made")
	}
	return nil
}

// failBuildsAfter makes every build after the first n fail.
func failBuildsAfter(t *testing.T, n int32, times int32) {
	t.Helper()
	var calls atomic.Int32
	buildHook = func() error {
		k := calls.Add(1)
		if k > n && (times < 0 || k <= n+times) {
			return errors.New("injected build failure")
		}
		return nil
	}
	t.Cleanup(func() { buildHook = nil })
}

// An edit in place that fails part way is never left serving: a rebuild of
// the edited scenario replaces it, or, if that fails, one of the scenario
// as it was; if that fails too, the API is paused. What Activity carries
// over is what it had before the edit.
func TestFailedInPlaceEditIsNeverServed(t *testing.T) {
	t.Run("the rebuild of the edit replaces it", func(t *testing.T) {
		s := newSideBySide(t, pair)
		for _, c := range []*Controller{s.a, s.b} {
			if _, err := c.ActivityStart(true); err != nil {
				t.Fatal(err)
			}
		}
		obstruct(t, s.a, "cluster-03")
		if err := addOneCluster(s.a); err != nil {
			t.Fatal(err)
		}
		withRebuild(func() {
			if err := addOneCluster(s.b); err != nil {
				t.Fatal(err)
			}
		})
		if got := len(s.a.applied().topo.Clusters()); got != 3 {
			t.Fatalf("%d clusters served, want 3", got)
		}
		la, lb := s.a.life.Settings, s.b.life.Settings
		if la.MinVMs != lb.MinVMs || la.MaxVMs != lb.MaxVMs {
			t.Errorf("Activity's bounds %d-%d after the failed edit, %d-%d rebuilt", la.MinVMs, la.MaxVMs, lb.MinVMs, lb.MaxVMs)
		}
		s.a.life.Settings, s.b.life.Settings = la, lb
		da := dumpVC(t, s.a, s.since)
		compareDumps(t, "recovered", da, "rebuilt", dumpVC(t, s.b, s.since))
		compareSaved(t, s.dirA, s.dirB)
	})
	t.Run("the scenario as it was replaces it", func(t *testing.T) {
		s := newSideBySide(t, pair)
		before := dumpVC(t, s.a, s.since)
		obstruct(t, s.a, "cluster-03")
		// the edit's own hook passes; the rebuild of the edit fails
		failBuildsAfter(t, 1, 1)
		if err := addOneCluster(s.a); err == nil {
			t.Fatal("the change was reported made")
		}
		if got := len(s.a.applied().topo.Clusters()); got != 2 {
			t.Fatalf("%d clusters served, want the 2 there were", got)
		}
		if got := len(s.a.applied().sc.ClusterKeys()); got != 2 {
			t.Fatalf("the scenario has %d clusters, want 2", got)
		}
		if s.a.Paused() {
			t.Fatal("paused, though the vCenter as it was was rebuilt")
		}
		compareDumps(t, "before", before, "restored", dumpVC(t, s.a, s.since))
	})
	t.Run("nothing can be built", func(t *testing.T) {
		s := newSideBySide(t, pair)
		before := dumpVC(t, s.a, s.since)
		obstruct(t, s.a, "cluster-03")
		failBuildsAfter(t, 1, -1)
		if err := addOneCluster(s.a); err == nil {
			t.Fatal("the change was reported made")
		}
		if !s.a.Paused() {
			t.Fatal("a partly edited vCenter is still served")
		}
		if _, err := methods.GetCurrentTime(context.Background(), s.ca); err == nil {
			t.Fatal("the API still answers")
		}
		s.a.SetPaused(false)
		if !s.a.Paused() {
			t.Fatal("resumed a partly edited vCenter")
		}
		buildHook = nil
		if got := len(s.a.applied().sc.ClusterKeys()); got != 2 {
			t.Fatalf("the scenario has %d clusters, want 2", got)
		}
		// a restart builds what was saved: the vCenter as it was
		s.a.Close()
		r := newCtlAt(t, pair(t), s.dirA, "h", s.clk.now)
		compareDumps(t, "before", before, "restarted", dumpVC(t, r, s.since))
	})
}

// A container view and a list view a tool holds agree, after an edit, with
// ones it creates afresh.
func TestViewsFollowAnInPlaceEdit(t *testing.T) {
	ctx := context.Background()
	c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
	client, _ := dumpClient(t, c)
	kinds := []string{"HostSystem", "ClusterComputeResource", "VirtualMachine", "Datastore"}
	vm := client.ServiceContent.ViewManager
	create := func() types.ManagedObjectReference {
		res, err := methods.CreateContainerView(ctx, client, &types.CreateContainerView{This: *vm, Container: client.ServiceContent.RootFolder, Type: kinds, Recursive: true})
		if err != nil {
			t.Fatal(err)
		}
		return res.Returnval
	}
	members := func(view types.ManagedObjectReference) map[types.ManagedObjectReference]bool {
		var v mo.ManagedObjectView
		if err := retrieveOne(ctx, client, view, &v); err != nil {
			t.Fatal(err)
		}
		out := map[types.ManagedObjectReference]bool{}
		for _, r := range v.View {
			out[r] = true
		}
		return out
	}
	held := create()
	_, hosts := clusterRefs(t, c, "dc-01/cluster-01")
	list, err := methods.CreateListView(ctx, client, &types.CreateListView{This: *vm, Obj: hosts[:1]})
	if err != nil {
		t.Fatal(err)
	}
	same := func(when string) {
		t.Helper()
		fresh := create()
		a, b := members(held), members(fresh)
		for r := range b {
			if !a[r] {
				t.Errorf("%s: the view held lacks %s", when, r)
			}
		}
		for r := range a {
			if !b[r] {
				t.Errorf("%s: the view held still has %s", when, r)
			}
		}
	}
	was := c.applied().sim
	must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 4, "vms": 2})
	same("after a cluster was added")
	if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
		t.Fatal(err)
	}
	same("after a cluster was removed")
	if c.applied().sim != was {
		t.Fatal("an edit was not made in place")
	}
	if members(list.Returnval)[hosts[0]] {
		t.Errorf("the list view still lists %s, whose cluster was removed", hosts[0])
	}
}

func retrieveOne(ctx context.Context, client *vim25.Client, ref types.ManagedObjectReference, dst any) error {
	res, err := methods.RetrievePropertiesEx(ctx, client, &types.RetrievePropertiesEx{This: client.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: ref.Type, PathSet: []string{"view"}}},
		ObjectSet: []types.ObjectSpec{{Obj: ref}},
	}}})
	if err != nil {
		return err
	}
	if res.Returnval == nil {
		return errors.New("nothing returned")
	}
	return mo.LoadObjectContent(res.Returnval.Objects, dst)
}

// A filter whose own object is removed hears that it left, and the
// collector's other filters go on.
func TestFilterOnARemovedObjectHearsItLeave(t *testing.T) {
	ctx := context.Background()
	c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
	client, _ := dumpClient(t, c)
	pc := client.ServiceContent.PropertyCollector
	_, hosts := clusterRefs(t, c, "dc-01/cluster-01")
	other, _ := clusterRefs(t, c, "dc-01/cluster-02")
	for _, spec := range []types.PropertyFilterSpec{
		{PropSet: []types.PropertySpec{{Type: "HostSystem", PathSet: []string{"name"}}}, ObjectSet: []types.ObjectSpec{{Obj: hosts[0]}}},
		{PropSet: []types.PropertySpec{{Type: "ClusterComputeResource", PathSet: []string{"name", "host"}}}, ObjectSet: []types.ObjectSpec{{Obj: other}}},
	} {
		if _, err := methods.CreateFilter(ctx, client, &types.CreateFilter{This: pc, Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}})
	if err != nil || first.Returnval == nil {
		t.Fatalf("first wait: %v", err)
	}
	version := first.Returnval.Version
	if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
		t.Fatal(err)
	}
	must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-02"}, map[string]any{"n": 1})
	left, grew := false, false
	for i := 0; i < 5 && !(left && grew); i++ {
		res, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(1)}})
		if err != nil {
			t.Fatalf("a wait after the edit: %v", err)
		}
		if res.Returnval == nil {
			break
		}
		version = res.Returnval.Version
		for _, f := range res.Returnval.FilterSet {
			for _, o := range f.ObjectSet {
				if o.Obj == hosts[0] && o.Kind == types.ObjectUpdateKindLeave {
					left = true
				}
				if o.Obj == other && o.Kind == types.ObjectUpdateKindModify {
					grew = true
				}
			}
		}
	}
	if !left {
		t.Error("the filter on the removed host did not hear it leave")
	}
	if !grew {
		t.Error("the other filter did not hear its cluster grow")
	}
}

// A reference removed and made again between two waits leaves before it
// enters again, whether the tool reads the updates a page at a time or
// all at once.
func TestReusedReferenceLeavesBeforeItEnters(t *testing.T) {
	for _, page := range []int32{0, 1} {
		t.Run(map[int32]string{0: "unpaged", 1: "one object a page"}[page], func(t *testing.T) {
			ctx := context.Background()
			c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
			client, _ := dumpClient(t, c)
			pc := client.ServiceContent.PropertyCollector
			spec := waitSpec(t, client)
			if _, err := methods.CreateFilter(ctx, client, &types.CreateFilter{This: pc, Spec: spec}); err != nil {
				t.Fatal(err)
			}
			opts := func(wait int32) *types.WaitOptions {
				o := &types.WaitOptions{MaxWaitSeconds: types.NewInt32(wait)}
				if page > 0 {
					o.MaxObjectUpdates = page
				}
				return o
			}
			seen := map[types.ManagedObjectReference]map[string]string{}
			version := ""
			drain := func(events map[types.ManagedObjectReference][]types.ObjectUpdateKind) {
				for {
					res, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: opts(0)})
					if err != nil {
						t.Fatal(err)
					}
					if res.Returnval == nil {
						return
					}
					applyUpdates(t, seen, res.Returnval)
					version = res.Returnval.Version
					for _, f := range res.Returnval.FilterSet {
						for _, o := range f.ObjectSet {
							if events != nil {
								events[o.Obj] = append(events[o.Obj], o.Kind)
							}
						}
					}
				}
			}
			drain(nil)
			// the VMs the removed host's numbers gave, which the added
			// host's numbers give again, with the same references
			refs := c.applied().sim.Clusters[0]
			before := append([]types.ManagedObjectReference(nil), refs.VMs...)
			must(t, c, "remove-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pick": []string{"esx04"}})
			var reused []types.ManagedObjectReference
			for _, ref := range before {
				if c.applied().sim.Get(ref) == nil {
					reused = append(reused, ref)
				}
			}
			must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
			if len(reused) == 0 {
				t.Fatal("removing the host removed no VM")
			}
			events := map[types.ManagedObjectReference][]types.ObjectUpdateKind{}
			drain(events)
			for _, ref := range reused {
				if c.applied().sim.Get(ref) == nil {
					continue
				}
				kinds := events[ref]
				left := false
				for _, k := range kinds {
					if k == types.ObjectUpdateKindLeave {
						left = true
					}
					if k == types.ObjectUpdateKindEnter && !left {
						t.Errorf("%s entered again without leaving: %v", ref, kinds)
						break
					}
				}
				if !left {
					t.Errorf("%s, removed and made again, never left: %v", ref, kinds)
				}
			}
			compareSeen(t, seen, readSpec(t, client, spec))
		})
	}
}

// pairInTwo is a datacenter of one cluster, twice.
func pairInTwo(t *testing.T) *scenario.Scenario {
	t.Helper()
	s := pair(t)
	s.Datacenters[0].Clusters = 1
	s.Datacenters = append(s.Datacenters, scenario.Datacenter{Name: "dc-02", Clusters: 1})
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// Removing the last cluster of a datacenter leaves the datacenter a build
// makes with no cluster, and adding one to it again, the datacenter a
// build makes with that cluster.
func TestRemovingADatacentersLastClusterMatchesRebuild(t *testing.T) {
	remove := func(t *testing.T, c *Controller) {
		if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, c *Controller)
	}{
		{"remove it", remove},
		{"remove it, then add one", func(t *testing.T, c *Controller) {
			remove(t, c)
			must(t, c, "add-cluster", nil, map[string]any{"dc": "dc-01", "count": 1, "hosts": 4, "vms": 2})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSideBySide(t, pairInTwo)
			if !s.edit(t, tc.edit) {
				t.Fatal("the edit was not made in place")
			}
			s.same(t)
		})
	}
}

// No task left after an edit names, as its object or its result, something
// the edit removed.
func TestRemovedObjectsLeaveNoTaskNamingThem(t *testing.T) {
	c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
	if _, err := c.ActivityStart(true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivityDoNow("dc-01/cluster-01", life.Adds, true); err != nil {
		t.Fatal(err)
	}
	was := c.applied().sim
	if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
		t.Fatal(err)
	}
	if c.applied().sim != was {
		t.Fatal("the cluster was not removed in place")
	}
	s := c.applied().sim
	for _, ref := range s.References() {
		task, ok := s.Get(ref).(*simulator.Task)
		if !ok {
			continue
		}
		info := task.Info
		if info.Entity != nil && s.Get(*info.Entity) == nil {
			t.Errorf("%s names %s, which is gone", ref, *info.Entity)
		}
		if r, ok := info.Result.(types.ManagedObjectReference); ok && s.Get(r) == nil {
			t.Errorf("%s has %s as its result, which is gone", ref, r)
		}
	}
}

// rawLogin signs in over /sdk and returns the session cookie.
func rawLogin(t *testing.T, url string) *http.Cookie {
	t.Helper()
	res := rawPost(t, url, nil, `<Login xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><userName>administrator@vsphere.local</userName><password>first-password</password></Login>`)
	for _, ck := range res.Cookies() {
		if ck.Name == "vmware_soap_session" {
			return ck
		}
	}
	t.Fatal("no session")
	return nil
}

func rawPost(t *testing.T, url string, cookie *http.Cookie, op string) *http.Response {
	t.Helper()
	body := `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body>` + op + `</soapenv:Body></soapenv:Envelope>`
	req, _ := http.NewRequest(http.MethodPost, url+"/sdk", strings.NewReader(body))
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", `"urn:vim25/8.0"`)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A datastore's address read while hosts are added in place is never the
// directory behind it.
func TestDatastoreFetchNeverSeesAnEditHalfMade(t *testing.T) {
	c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
	srv := httptest.NewServer(c)
	defer srv.Close()
	cookie := rawLogin(t, srv.URL)
	ds := c.applied().sim.Clusters[0].Datastore
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Value
	url := regexp.MustCompile(`<returnval[^>]*>([^<]*)</returnval>`)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				res := rawPost(t, srv.URL, cookie, `<Fetch xmlns="urn:vim25"><_this type="Datastore">`+ds.Value+`</_this><prop>info.url</prop></Fetch>`)
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if m := url.FindSubmatch(b); m != nil && !bytes.HasPrefix(m[1], []byte("ds:///")) {
					bad.Store(string(m[1]))
				}
			}
		}()
	}
	// and a tool that waits for the datastore's changes
	client, _ := dumpClient(t, c)
	pc := client.ServiceContent.PropertyCollector
	ctx := context.Background()
	if _, err := methods.CreateFilter(ctx, client, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "Datastore", PathSet: []string{"info", "info.url", "summary.url", "host"}}},
		ObjectSet: []types.ObjectSpec{{Obj: ds}},
	}}); err != nil {
		t.Fatal(err)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		version := ""
		for {
			select {
			case <-stop:
				return
			default:
			}
			res, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(1)}})
			if err != nil || res.Returnval == nil {
				continue
			}
			version = res.Returnval.Version
			for _, f := range res.Returnval.FilterSet {
				for _, o := range f.ObjectSet {
					for _, p := range o.ChangeSet {
						var u string
						switch v := p.Val.(type) {
						case string:
							u = v
						case types.VsanDatastoreInfo:
							u = v.Url
						case *types.VsanDatastoreInfo:
							u = v.Url
						case types.DatastoreSummary:
							u = v.Url
						}
						if u != "" && !strings.HasPrefix(u, "ds:///") && p.Name != "host" {
							bad.Store(p.Name + "=" + u)
						}
					}
				}
			}
		}
	}()
	for i := 0; i < 3; i++ {
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	}
	close(stop)
	wg.Wait()
	if v := bad.Load(); v != nil {
		t.Errorf("a read of the datastore's address got %q while hosts were added", v)
	}
}

// A vSAN request's cluster is resolved while hosts are added in place
// (with -race, the maps it reads are written then).
func TestVsanTargetDuringAnEdit(t *testing.T) {
	c := newCtlAt(t, pair(t), "", "h", (&clock{t: monday9}).now)
	refs := c.applied().sim.Clusters[0]
	key := refs.Cluster.Key
	env := c.applied().sim.Env
	bodies := [][]byte{
		[]byte(`<cluster type="ClusterComputeResource">` + refs.Ref.Value + `</cluster>`),
		[]byte(`<host type="HostSystem">` + refs.Hosts[0].Value + `</host>`),
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, b := range bodies {
				if _, cl := env.Target(b); cl != key {
					t.Errorf("resolved %q to %q", b, cl)
					return
				}
			}
		}
	}()
	must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	close(stop)
	wg.Wait()
}
