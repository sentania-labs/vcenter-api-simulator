package sim

import (
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// A host given another build of the same release serves that build after
// a rebuild; a host configured as before keeps what Activity did to it.
func TestRestoreKeepsANewBuildOfTheSameRelease(t *testing.T) {
	sc := lifeScenario(t)
	reg := registry.InMemory("product")
	s := lifeSim(t, sc, reg)
	l := s.Life()
	// Activity patched every host in place
	for _, refs := range s.Clusters {
		for _, ref := range refs.Hosts {
			hs := l.host(ref)
			hs.Config.Product.Build = "patched"
		}
	}
	live := l.Snapshot()

	// the same configuration: the patch stays
	same := lifeSim(t, sc, reg)
	same.Life().Restore(live)
	if b := same.Life().host(same.Clusters[0].Hosts[0]).Config.Product.Build; b != "patched" {
		t.Errorf("same configuration: build %q, want the patched one", b)
	}

	// another build of the same release for the first cluster
	next := *sc
	h := topology.Generate(sc, reg.Clone()).Clusters()[0].Hosts[0].Version
	v := h
	v.Preset, v.Build = "", "99999999"
	v.FullName = strings.Replace(h.FullName, h.Build, v.Build, 1)
	next.HostVersions = nil
	next.ESX = v
	if err := next.Validate(); err != nil {
		t.Fatal(err)
	}
	changed := lifeSim(t, &next, reg)
	changed.Life().Restore(live)
	if b := changed.Life().host(changed.Clusters[0].Hosts[0]).Config.Product.Build; b != "99999999" {
		t.Errorf("new build: served %q, want 99999999", b)
	}
}
