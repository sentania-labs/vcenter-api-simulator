package main

import (
	"slices"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/control"
	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// -describe reports the API version and the families of the release the
// scenario serves.
func TestDescribeFollowsRelease(t *testing.T) {
	for _, tc := range []struct {
		preset, api string
		families    int
	}{{"9.1.1", "9.1.1.0", 69}, {"9.1.2", "9.1.2.0", 70}} {
		sc := scenario.Phase1("describe")
		sc.VCenter = scenario.Version{Preset: tc.preset}
		if err := sc.Validate(); err != nil {
			t.Fatal(err)
		}
		d := describeTopology(topology.Generate(sc, registry.InMemory(sc.Seed)))
		has := slices.ContainsFunc(d.Projection.Families, func(f control.FamilyProj) bool { return f.Family == "object-store-vsan-cluster" })
		if d.APIVersion != tc.api || len(d.Projection.Families) != tc.families || has != (tc.families == 70) {
			t.Errorf("%s: apiVersion %q, %d families, added family %v", tc.preset, d.APIVersion, len(d.Projection.Families), has)
		}
	}
}
