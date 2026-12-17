package control

import (
	"reflect"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/life"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// vmRefsOf is every VM's reference by name.
func vmRefsOf(c *Controller) map[string]string {
	out := map[string]string{}
	for _, refs := range c.applied().sim.Clusters {
		for i, vm := range refs.Cluster.LiveVMs() {
			out[vm.Name] = refs.VMs[i].Value
		}
	}
	return out
}

// The first VMs Activity adds to an inventory with none have the same
// references after a restart.
func TestTheFirstVMsOfAnEmptyInventoryKeepTheirReferencesAcrossARestart(t *testing.T) {
	sc := func() *scenario.Scenario {
		s := lively(t)
		s.Defaults.VMs.PerHost = scenario.IntPtr(0)
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	dir := t.TempDir()
	clk := &clock{t: monday9}
	c := newCtlAt(t, sc(), dir, "h", clk.now)
	if _, err := c.ActivityStart(true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivityLimits(0, 3); err != nil {
		t.Fatal(err)
	}
	key := c.applied().topo.Clusters()[0].Key
	for i := 0; i < 2; i++ {
		if _, err := c.ActivityDoNow(key, life.Adds, true); err != nil {
			t.Fatal(err)
		}
	}
	want := vmRefsOf(c)
	if len(want) != 2 {
		t.Fatalf("%d VMs were added, want 2: %v", len(want), want)
	}
	c.Close()
	again := newCtlAt(t, sc(), dir, "h", clk.now)
	if got := vmRefsOf(again); !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart the VMs are %v; they were %v", got, want)
	}
}
