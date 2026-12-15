package topology

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// legacyTopologyDigest covers the generated topology and the registry keys and
// serials. Assert and cut the parent links so the topology can be encoded.
func legacyTopologyDigest(t *testing.T, s *scenario.Scenario) string {
	t.Helper()
	r := registry.InMemory(s.Seed)
	topo := Generate(s, r)
	h := sha256.New()
	enc := json.NewEncoder(h)
	write := func(value any) {
		t.Helper()
		if err := enc.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	for _, dc := range topo.Datacenters {
		for _, cl := range dc.Clusters {
			if cl.Datacenter != dc {
				t.Fatal("cluster datacenter link")
			}
			cl.Datacenter = nil
			write(cl.hasPinnedVM)
			if cl.live == nil || cl.live.Load() != nil || cl.perfOff == nil || cl.perfOff.Load() || cl.usedDelta == nil {
				t.Fatal("cluster live state differs from its generated state")
			}
			write(cl.PrimaryOnline())
			write(cl.UsedDelta())
			for _, host := range cl.Hosts {
				if host.Cluster != cl {
					t.Fatal("host cluster link")
				}
				host.Cluster = nil
			}
			for _, vm := range cl.VMs {
				if vm.Cluster != cl {
					t.Fatal("VM cluster link")
				}
				vm.Cluster = nil
				write(vm.SnapshotBytes())
			}
		}
	}
	write(topo)
	for _, key := range r.Keys() {
		write(key)
		write(r.Serial(key))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestLegacyTopologyUnchanged(t *testing.T) {
	examples, err := filepath.Glob("../../examples/scenarios/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	examples = append(examples, "testdata/legacy-rich.yaml")
	digests := map[string]string{"built-in-phase1": legacyTopologyDigest(t, scenario.Phase1("legacy-compatibility"))}
	for _, path := range examples {
		if filepath.Base(path) == "nfs-only.yaml" {
			continue // introduced after the baseline
		}
		s, err := scenario.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		digests[filepath.Base(path)] = legacyTopologyDigest(t, s)
	}
	baseline, err := os.ReadFile("testdata/legacy-topology.sha256")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(baseline)), "\n") {
		want, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("invalid baseline line %q", line)
		}
		t.Run(name, func(t *testing.T) {
			if got := digests[name]; got != want {
				t.Fatalf("topology digest = %q, want %q", got, want)
			}
		})
		delete(digests, name)
	}
	if len(digests) != 0 {
		t.Fatalf("missing baseline for %v", digests)
	}
}
