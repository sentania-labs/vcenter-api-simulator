package sim_test

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// VMware's Java client (Orchestrator) watches VMs through a ListView it fills
// with ModifyListView, 40 VMs at a time. vcsim's filter forgot everything it
// had sent on each view change, so every batch re-entered the whole view.

const vimFilter = "*simulator.PropertyFilter"

type pagingEnv struct {
	*env
	vms []types.ManagedObjectReference
	pc  types.ManagedObjectReference
}

func startPaging(t *testing.T) *pagingEnv {
	t.Helper()
	sc := scenario.Phase1("wait-paging")
	sc.Datacenters[0].Clusters = 2
	sc.Defaults.Hosts = 8
	sc.Defaults.VMs.PerHost = scenario.IntPtr(20)
	e := startTopology(t, topology.Generate(sc, registry.InMemory(sc.Seed)))
	p := &pagingEnv{env: e}
	for _, cl := range e.sim.Clusters {
		p.vms = append(p.vms, cl.VMs...)
	}
	if len(p.vms) != 320 {
		t.Fatalf("topology has %d VMs, want 320", len(p.vms))
	}
	pc, err := methods.CreatePropertyCollector(context.Background(), e.client, &types.CreatePropertyCollector{This: e.client.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	p.pc = pc.Returnval
	return p
}

func (p *pagingEnv) listView(t *testing.T, vms []types.ManagedObjectReference) types.ManagedObjectReference {
	t.Helper()
	v, err := methods.CreateListView(context.Background(), p.client, &types.CreateListView{This: *p.client.ServiceContent.ViewManager, Obj: vms})
	if err != nil {
		t.Fatal(err)
	}
	return v.Returnval
}

// viewFilter is Orchestrator's filter: every VM property, partial updates,
// through the view.
func (p *pagingEnv) viewFilter(t *testing.T, view types.ManagedObjectReference, traversal string) types.ManagedObjectReference {
	t.Helper()
	f, err := methods.CreateFilter(context.Background(), p.client, &types.CreateFilter{This: p.pc, PartialUpdates: true, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "VirtualMachine", All: types.NewBool(true)}},
		ObjectSet: []types.ObjectSpec{{Obj: view, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{SelectionSpec: types.SelectionSpec{Name: "traverseEntities"}, Type: traversal, Path: "view"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

func (p *pagingEnv) modify(t *testing.T, view types.ManagedObjectReference, add []types.ManagedObjectReference) {
	t.Helper()
	if _, err := methods.ModifyListView(context.Background(), p.client, &types.ModifyListView{This: view, Add: add}); err != nil {
		t.Fatal(err)
	}
}

// drain follows the versions from version until a set that is not
// truncated, with maxObjectUpdates 50, and counts the VMs that entered.
func drain(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference, version string) (string, map[types.ManagedObjectReference]int) {
	t.Helper()
	enters := map[types.ManagedObjectReference]int{}
	for pages := 0; ; pages++ {
		if pages > 100 {
			t.Fatal("the update set never ended")
		}
		r, err := methods.WaitForUpdatesEx(context.Background(), c, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(3), MaxObjectUpdates: 50}})
		if err != nil {
			t.Fatal(err)
		}
		u := r.Returnval
		if u == nil {
			t.Fatalf("no update after %d pages at version %q", pages, version)
		}
		for _, f := range u.FilterSet {
			for _, o := range f.ObjectSet {
				if o.Kind == types.ObjectUpdateKindEnter {
					enters[o.Obj]++
				}
			}
		}
		version = u.Version
		if u.Truncated == nil || !*u.Truncated {
			return version, enters
		}
	}
}

func wantEnters(t *testing.T, label string, got map[types.ManagedObjectReference]int, want []types.ManagedObjectReference) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d VMs entered, want %d", label, len(got), len(want))
	}
	for _, ref := range want {
		if got[ref] != 1 {
			t.Fatalf("%s: %s entered %d times, want once", label, ref, got[ref])
		}
	}
}

// Each ModifyListView enters only the VMs it added.
func TestListViewAddEntersOnlyNew(t *testing.T) {
	p := startPaging(t)
	view := p.listView(t, nil)
	p.viewFilter(t, view, "ListView")
	p.modify(t, view, p.vms[:40])
	version, enters := drain(t, p.client, p.pc, "")
	wantEnters(t, "first 40", enters, p.vms[:40])
	total := 40
	for i := 40; i < len(p.vms); i += 40 {
		p.modify(t, view, p.vms[i:i+40])
		version, enters = drain(t, p.client, p.pc, version)
		wantEnters(t, "batch", enters, p.vms[i:i+40])
		total += len(enters)
	}
	if total != 320 {
		t.Fatalf("%d VMs entered in total, want 320", total)
	}
}

// A first wait on a view filled before the filter still enters every VM
// once, and a resync (empty version) sends them all again. After the resync
// an add still enters only the new VMs.
func TestListViewFirstWaitAndResync(t *testing.T) {
	p := startPaging(t)
	view := p.listView(t, p.vms[:280])
	p.viewFilter(t, view, "ListView")
	_, enters := drain(t, p.client, p.pc, "")
	wantEnters(t, "first wait", enters, p.vms[:280])
	if _, err := methods.CancelWaitForUpdates(context.Background(), p.client, &types.CancelWaitForUpdates{This: p.pc}); err != nil {
		t.Fatal(err)
	}
	version, enters := drain(t, p.client, p.pc, "")
	wantEnters(t, "resync", enters, p.vms[:280])
	p.modify(t, view, p.vms[280:])
	_, enters = drain(t, p.client, p.pc, version)
	wantEnters(t, "add after resync", enters, p.vms[280:])
}

// Filters that do not traverse a ListView keep vcsim's own listener and
// behaviour.
func TestNonListViewFiltersUnchanged(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	cv, err := methods.CreateContainerView(ctx, p.client, &types.CreateContainerView{This: *p.client.ServiceContent.ViewManager, Container: p.client.ServiceContent.RootFolder, Type: []string{"VirtualMachine"}, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	containerFilter := p.viewFilter(t, cv.Returnval, "ContainerView")
	_, enters := drain(t, p.client, p.pc, "")
	wantEnters(t, "container view", enters, p.vms)
	plain := clusterFilter(t, p.env, p.client, p.pc)
	for _, f := range []types.ManagedObjectReference{containerFilter, plain} {
		if got := sim.HandlerType(p.sim, f); got != vimFilter {
			t.Fatalf("filter %s has listener %q, want vcsim's %s", f, got, vimFilter)
		}
	}
}

// The ListView filter's listener is replaced, and destroying the filter
// leaves none behind, before and after a resync re-creates it.
func TestListViewFilterListener(t *testing.T) {
	p := startPaging(t)
	ctx := context.Background()
	view := p.listView(t, p.vms[:10])
	f := p.viewFilter(t, view, "ListView")
	if got := sim.HandlerType(p.sim, f); got == vimFilter || got == "" {
		t.Fatalf("listener %q, want the repository's quiet listener", got)
	}
	drain(t, p.client, p.pc, "")
	if got := sim.HandlerType(p.sim, f); got == vimFilter || got == "" {
		t.Fatalf("after resync: listener %q, want the repository's quiet listener", got)
	}
	if _, err := methods.DestroyPropertyFilter(ctx, p.client, &types.DestroyPropertyFilter{This: f}); err != nil {
		t.Fatal(err)
	}
	if sim.HandlerRegistered(p.sim, f) {
		t.Fatal("a listener is left for the destroyed filter")
	}
}
