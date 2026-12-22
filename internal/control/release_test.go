package control

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

func startRelease(t *testing.T, dir, source string, sc *scenario.Scenario) *Controller {
	t.Helper()
	c, err := New(Options{Scenario: sc, SourceHash: source, DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// serves checks what vCenter and every host say, and what is on disk.
func serves(t *testing.T, c *Controller, vc, esx string) {
	t.Helper()
	topo := c.applied().topo
	if got := topo.VCenterVersion.Version; got != vc {
		t.Fatalf("vCenter %s, want %s", got, vc)
	}
	for _, cl := range topo.Clusters() {
		for _, h := range cl.Hosts {
			if h.Version.Version != esx {
				t.Fatalf("host %s is %s, want %s", h.Key, h.Version.Version, esx)
			}
		}
	}
	st, err := loadState(c.statePath())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := decodeScenarioJSON(st.Scenario, c.opts.Scenario)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := saved.VCenterVersion(); err != nil || saved.VCenter == (scenario.Version{}) || v.Version != vc {
		t.Fatalf("recorded %+v (%v), want %s", saved.VCenter, err, vc)
	}
}

// forget rewrites console.json as a release that recorded no version did.
func forget(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "console.json")
	st, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	var sc map[string]any
	if err := json.Unmarshal(st.Scenario, &sc); err != nil {
		t.Fatal(err)
	}
	delete(sc, "vcenterVersion")
	if st.Scenario, err = json.Marshal(sc); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".previous"); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestNewDataDirectoryRecordsTheDefault(t *testing.T) {
	dir := t.TempDir()
	c := startRelease(t, dir, "a", small(t))
	serves(t, c, "9.1.2", "9.1.2")
	c.Close()
	serves(t, startRelease(t, dir, "a", small(t)), "9.1.2", "9.1.2")
}

// The recorded release holds when it is not the default, for the saved state
// and for an edited scenario file.
func TestRecordedReleaseOutlivesTheDefault(t *testing.T) {
	dir := t.TempDir()
	old := small(t)
	old.VCenter = scenario.Version{Preset: "9.0"}
	startRelease(t, dir, "a", old).Close()
	for _, source := range []string{"a", "edited", "edited"} {
		c := startRelease(t, dir, source, small(t))
		serves(t, c, "9.0.0", "9.0.0")
		c.Close()
	}
	// console.json removed by hand: the previous generation still says
	if err := os.Remove(filepath.Join(dir, "console.json")); err != nil {
		t.Fatal(err)
	}
	serves(t, startRelease(t, dir, "a", small(t)), "9.0.0", "9.0.0")
}

func TestDataDirectoryWithNoRecordIs911(t *testing.T) {
	for _, source := range []string{"a", "edited"} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			c := startRelease(t, dir, "a", small(t))
			id := c.applied().topo.InstanceUUID
			c.Close()
			forget(t, dir)
			c = startRelease(t, dir, source, small(t))
			serves(t, c, "9.1.1", "9.1.1")
			if got := c.applied().topo.InstanceUUID; got != id {
				t.Fatalf("instance uuid changed: %s, was %s", got, id)
			}
			c.Close()
			serves(t, startRelease(t, dir, source, small(t)), "9.1.1", "9.1.1")
		})
	}
	t.Run("registry only", func(t *testing.T) {
		dir := t.TempDir()
		reg, err := registry.Open(filepath.Join(dir, "registry.json"), "small", false)
		if err != nil {
			t.Fatal(err)
		}
		topology.Generate(small(t), reg)
		if err := reg.Save(); err != nil {
			t.Fatal(err)
		}
		serves(t, startRelease(t, dir, "a", small(t)), "9.1.1", "9.1.1")
	})
}

func TestExplicitSettingsChangeTheRelease(t *testing.T) {
	dir := t.TempDir()
	startRelease(t, dir, "a", small(t)).Close()

	// the scenario file: vCenter, then a cluster and a host of it
	file := small(t)
	file.VCenter = scenario.Version{Preset: "9.0"}
	c := startRelease(t, dir, "b", file)
	serves(t, c, "9.0.0", "9.0.0")
	c.Close()
	file = small(t)
	cluster := file.ClusterKeys()[0]
	override(file, cluster).ESX = scenario.Version{Preset: "8.0u3"}
	file.HostVersions = map[string]scenario.Version{cluster + "/esx01": {Preset: "9.0"}}
	c = startRelease(t, dir, "c", file)
	if got := c.applied().topo.VCenterVersion.Version; got != "9.0.0" {
		t.Fatalf("vCenter %s", got)
	}
	hosts := c.applied().topo.Clusters()[0].Hosts
	if hosts[0].Version.Version != "9.0.0" || hosts[1].Version.Version != "8.0.3" {
		t.Fatalf("hosts %s and %s", hosts[0].Version.Version, hosts[1].Version.Version)
	}
	c.Close()

	// the console's change-version task, kept across restarts
	c = startRelease(t, dir, "d", small(t))
	must(t, c, "vcenter-version", nil, map[string]any{"vc": "9.1.2", "hosts": "all"})
	serves(t, c, "9.1.2", "9.1.2")

	// a configuration document without the version leaves the release alone
	must(t, c, "vcenter-version", nil, map[string]any{"vc": "9.0", "hosts": "all"})
	next := Strip(c.applied().sc)
	next.VCenter, next.Domain = scenario.Version{}, "changed.invalid"
	doc, err := scenario.Document(next, configHeader)
	if err != nil {
		t.Fatal(err)
	}
	must(t, c, "config", nil, map[string]any{"yaml": string(doc)})
	if got := c.applied().sc.Domain; got != "changed.invalid" {
		t.Fatalf("document not applied: domain %q", got)
	}
	serves(t, c, "9.0.0", "9.0.0")
	c.Close()
	for _, source := range []string{"d", "e"} {
		c = startRelease(t, dir, source, small(t))
		serves(t, c, "9.0.0", "9.0.0")
		c.Close()
	}
}

// Without a data directory there is nothing to keep: the default.
func TestNoDataDirectoryUsesTheDefault(t *testing.T) {
	sc := small(t)
	topo := topology.Generate(sc, registry.InMemory(sc.Seed))
	if got := topo.VCenterVersion.Version; got != "9.1.2" {
		t.Fatalf("vCenter %s", got)
	}
}
