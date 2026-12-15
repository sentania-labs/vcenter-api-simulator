package scenario_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// edgeScenarios set every value the format lets be zero or empty on
// purpose, where leaving it out would mean something else.
func edgeScenarios() map[string]*scenario.Scenario {
	out := map[string]*scenario.Scenario{}
	add := func(name string, change func(s *scenario.Scenario)) {
		s := scenario.Phase1("edge-" + name)
		change(s)
		out[name] = s
	}
	add("zero VM range", func(s *scenario.Scenario) { s.Vary.VMsPerHost = &scenario.Range{} })
	add("zero domWorlds range", func(s *scenario.Scenario) { s.Vary.DomWorlds = &scenario.Range{} })
	add("both ranges zero and hosts drawn", func(s *scenario.Scenario) {
		s.Vary.VMsPerHost, s.Vary.DomWorlds, s.Vary.Hosts = &scenario.Range{}, &scenario.Range{}, []int{3, 4}
	})
	add("empty per-host version", func(s *scenario.Scenario) {
		s.ESX = scenario.Version{Preset: "9.0"}
		s.HostVersions = map[string]scenario.Version{s.ClusterKeys()[0] + "/esx01": {}}
	})
	add("zero counts in an override", func(s *scenario.Scenario) {
		off := false
		s.Clusters = []scenario.ClusterOverride{{Key: s.ClusterKeys()[0], ClusterSpec: scenario.ClusterSpec{
			Dedup: &off, Compression: &off, StatsPrimary: &off,
			Host: scenario.HostSpec{DomWorlds: scenario.IntPtr(0), LocalDevices: scenario.IntPtr(0)},
			VMs:  scenario.VMSpec{PerHost: scenario.IntPtr(0), Rightsizing: &scenario.Rightsizing{}}}}}
	})
	add("zero latency for one family", func(s *scenario.Scenario) {
		s.Latency.PerfQuery = &scenario.Delay{FixedMs: 50}
		s.Latency.Families = map[string]scenario.Delay{"host-cpu": {}}
		s.Latency.SDK = &scenario.Delay{}
	})
	return out
}

// Writing a scenario as a document and reading it back gives a scenario
// that builds exactly the same environment, for every shipped example and
// for every value that is meaningful when zero or empty.
func TestDocumentBuildsTheSameTopology(t *testing.T) {
	all := edgeScenarios()
	files, _ := filepath.Glob("../../examples/scenarios/*.yaml")
	if len(files) == 0 {
		t.Fatal("no examples")
	}
	for _, f := range files {
		s, err := scenario.Load(f)
		if err != nil {
			t.Fatal(err)
		}
		all[filepath.Base(f)] = s
	}
	for name, s := range all {
		s.Auth, s.TLS = scenario.Auth{}, scenario.TLS{}
		if err := s.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		doc, err := scenario.Document(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		back, _, probs := scenario.ReadDocument(doc)
		if len(probs) > 0 {
			t.Fatalf("%s: %v\n%s", name, probs, doc)
		}
		if err := back.Validate(); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, doc)
		}
		a, _ := json.Marshal(s)
		b, _ := json.Marshal(back)
		if string(a) != string(b) {
			t.Errorf("%s: the scenario changed:\n%s\n%s\n%s", name, a, b, doc)
		}
		ta := topology.Generate(s, registry.InMemory(s.Seed))
		tb := topology.Generate(back, registry.InMemory(s.Seed))
		if !reflect.DeepEqual(ta, tb) {
			t.Errorf("%s: a different topology from the document:\n%s", name, doc)
		}
	}
}
