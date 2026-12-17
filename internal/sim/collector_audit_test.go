package sim_test

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
)

// Tests for the collector findings of the v0.7.1 correctness audit.

func createFilter(t *testing.T, e *env, pc types.ManagedObjectReference, spec types.PropertyFilterSpec) types.ManagedObjectReference {
	t.Helper()
	f, err := methods.CreateFilter(context.Background(), e.client, &types.CreateFilter{This: pc, Spec: spec})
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
	createFilter(t, e, pc, vmNameSpec(types.ObjectSpec{Obj: a}))
	version, got := waitOnce(t, e.client, pc, "")
	wantKinds(t, "snapshot", got, a, types.ObjectUpdateKindEnter)

	createFilter(t, e, pc, vmNameSpec(throughListView(view.Returnval)))
	version, got = waitOnce(t, e.client, pc, version)
	wantKinds(t, "new filter", got, b, types.ObjectUpdateKindEnter)
	if len(got) != 1 {
		t.Fatalf("new filter: got %v, want only %s", got, b)
	}

	rename(t, e.client, b, "audit-renamed")
	_, got = waitOnce(t, e.client, pc, version)
	wantKinds(t, "rename", got, b, types.ObjectUpdateKindModify)
}
