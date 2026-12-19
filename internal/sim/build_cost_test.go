package sim_test

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// TestBuildCost reports how long a build takes and how much heap stays
// live after it, at the two sizes issue 116 measured. It only runs when
// asked for, since it takes a while:
//
//	VCSIM_BUILD_COST=1 go test ./internal/sim -run TestBuildCost -v
func TestBuildCost(t *testing.T) {
	if os.Getenv("VCSIM_BUILD_COST") == "" {
		t.Skip("set VCSIM_BUILD_COST=1 to measure")
	}
	for _, size := range []struct {
		name              string
		clusters, perHost int
	}{
		{"300 clusters of 4 hosts, 1,200 VMs", 300, 1},
		{"25 clusters of 4 hosts, 5,000 VMs", 25, 50},
	} {
		doc := fmt.Sprintf("seed: build-cost\ndatacenters:\n  - name: dc-01\n    clusters: %d\ndefaults:\n  hosts: 4\n  host: {threads: 32, domWorlds: 12, vsanPnics: 2, claimedDevices: 1, localDevices: 1}\n  vms: {perHost: %d, disksPerVM: 1}\n", size.clusters, size.perHost)
		sc, err := scenario.Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		heap := func() uint64 {
			runtime.GC()
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			return m.HeapAlloc
		}
		var best time.Duration
		var live uint64
		for run := 0; run < 3; run++ {
			reg := registry.InMemory(sc.Seed)
			topo := topology.Generate(sc, reg)
			before := heap()
			start := time.Now()
			s, err := sim.New(sim.Options{Topology: topo, Registry: reg})
			if err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			live = heap() - before
			s.Close()
			runtime.KeepAlive(topo)
			if best == 0 || took < best {
				best = took
			}
		}
		t.Logf("%s: build %.2f s (best of 3), live heap of the built vCenter %.0f MB", size.name, best.Seconds(), float64(live)/(1<<20))
	}
}
