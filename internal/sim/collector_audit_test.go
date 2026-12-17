package sim_test

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/session"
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
