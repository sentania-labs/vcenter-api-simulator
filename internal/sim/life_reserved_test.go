package sim

import (
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
)

// A VM Activity adds after a restart takes a range of its own, above every
// reservation, also those of objects the restart did not build (VMs removed
// since keep theirs). Builds before v0.6.0 left the reference counter at the
// end of the last object built, so such a VM took a range inside a removed
// object's reservation, identical to it or staggered against it.
func TestAVMAddedAfterARestartTakesNoReservedRange(t *testing.T) {
	sc := lifeScenario(t)
	reg := registry.InMemory("life")
	lifeSim(t, sc, reg)
	// what a removed VM leaves behind: its reservation, far above
	// everything the next build makes
	gone := reg.Serial("vm/removed-since")
	far := reg.MorefHigh() + 500
	reg.SetMorefRange(gone, registry.MorefRange{Start: far, End: far + 2})
	s := lifeSim(t, sc, reg)
	if _, _, err := s.Life().AddVM(s.Clusters[0].Cluster.Key, 1); err != nil {
		t.Fatal(err)
	}
	added := gone + 1
	got, ok := reg.MorefRange(added)
	if !ok || got.Start < far+2 {
		t.Fatalf("the added VM (serial %d) took %v, inside the reservations that end at %d", added, got, far+2)
	}
}
