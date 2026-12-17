package sim

import (
	"testing"

	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// The first VMs Activity adds to an inventory that has none keep their
// references across a rebuild, as later ones do: there is no built VM to
// read the reserved interval from, so it is taken from the creation itself.
func TestTheFirstAddedVMsKeepTheirReferences(t *testing.T) {
	sc := lifeScenario(t)
	sc.Defaults.VMs.PerHost = scenario.IntPtr(0)
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	reg := registry.InMemory("life")
	s := lifeSim(t, sc, reg)
	l := s.Life()
	keys := []string{s.Clusters[0].Cluster.Key, s.Clusters[1].Cluster.Key}
	added := map[string][]int{}
	l.VMAdded = func(c string, n int) { added[c] = append(added[c], n) }
	// two in one cluster and one in the other: the first of all, one that
	// follows it, and the first of a cluster that had none
	for _, key := range []string{keys[0], keys[0], keys[1]} {
		if _, _, err := l.AddVM(key, 1); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]types.ManagedObjectReference{}
	for _, key := range keys {
		for n, v := range l.vms[key] {
			want[n] = v.ref
		}
		sc.Clusters = append(sc.Clusters, scenario.ClusterOverride{Key: key, AddedVMs: added[key]})
	}
	if len(want) != 3 {
		t.Fatalf("%d VMs were added, want 3", len(want))
	}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	again := lifeSim(t, sc, reg)
	for _, key := range keys {
		for n, v := range again.Life().vms[key] {
			if v.ref != want[n] {
				t.Errorf("a rebuild changed %s from %s to %s", n, want[n].Value, v.ref.Value)
			}
			delete(want, n)
		}
	}
	if len(want) != 0 {
		t.Errorf("a rebuild lost %v", want)
	}
}
