package control

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// The estimate follows what a change was measured to peak at (issue 116),
// within 30% at every size measured.
func TestMemoryEstimateMatchesMeasurements(t *testing.T) {
	for _, m := range []struct {
		hosts, vms int
		peakMB     float64 // peak RSS during one add-cluster
	}{
		{40, 40, 82}, {200, 200, 156}, {400, 400, 257}, {1200, 1200, 596},
		{100, 5000, 455}, {200, 20000, 1356}, {400, 60000, 4104},
	} {
		p := &Projection{Hosts: m.hosts, VMs: m.vms}
		got := float64(changePeak(p)) / 1e6
		if off := got/m.peakMB - 1; off < -0.3 || off > 0.3 {
			t.Errorf("%d hosts, %d VMs: estimate %.0f MB, measured %.0f MB (%+.0f%%)", m.hosts, m.vms, got, m.peakMB, off*100)
		}
		if need := MemoryRequired(p); float64(need) < got*1e6 {
			t.Errorf("%d hosts, %d VMs: allows %d MiB, less than a change needs", m.hosts, m.vms, need/mib)
		}
	}
}

func TestMemoryPlanning(t *testing.T) {
	small := &Projection{Hosts: 4, VMs: 4}
	large := &Projection{Hosts: 215, VMs: 5009, NVMe: 2580, LocalDisks: 215}
	if MemoryRequired(small) != 128*mib || MemoryRequired(large) != 1024*mib {
		t.Fatalf("budgets %d %d", MemoryRequired(small)/mib, MemoryRequired(large)/mib)
	}
	if !strings.Contains(memoryLine(large, 512*mib).T, "will not fit") || !strings.Contains(memoryLine(large, 512*mib).T, "1024 MiB") {
		t.Fatal(memoryLine(large, 512*mib))
	}
	if strings.Contains(memoryLine(large, 0).T, "limit") {
		t.Fatal("unknown limit must not claim one")
	}
	root := t.TempDir()
	leaf := filepath.Join(root, "slice", "scope")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	for p, v := range map[string]string{root: "max", filepath.Dir(leaf): "536870912", leaf: "max"} {
		if err := os.WriteFile(filepath.Join(p, "memory.max"), []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if n := limitUnder(root, "/slice/scope"); n != 512*mib {
		t.Fatal(n)
	}
}
func TestStateSaveFailureKeepsServing(t *testing.T) {
	sc := scenario.Phase1("full-volume")
	dir := t.TempDir()
	// A preexisting state lets this startup exercise the publication path.
	if err := os.WriteFile(filepath.Join(dir, "console.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	fault := obstructPreviousState(t, dir)
	c, err := New(Options{Scenario: sc, DataDir: dir, AnyLogin: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.unsaved == "" {
		t.Fatal("unsaved state not reported")
	}
	w := httptest.NewRecorder()
	c.ServeHTTP(w, httptest.NewRequest("GET", "/sdk/vimServiceVersions.xml", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	next := clone(c.applied().sc)
	next.Defaults.Hosts++
	c.mu.Lock()
	_, err = c.applyScenario(next, false)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if c.applied().sc.Defaults.Hosts != next.Defaults.Hosts {
		t.Fatal("change did not take effect")
	}
	if err := os.Remove(fault); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.save()
	c.mu.Unlock()
	if c.unsaved != "" {
		t.Fatal(c.unsaved)
	}
	if st, err := loadState(c.statePath()); err != nil || st.Registry == nil {
		t.Fatalf("saved state has no registry: %v", err)
	}
}

func TestDiscoveryDoesNotWaitForRebuildLock(t *testing.T) {
	c := newCtl(t, small(t), "", "health")
	c.mu.Lock() // applyScenario holds this while building the replacement.
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		c.ServeHTTP(w, httptest.NewRequest("GET", "/sdk/vimServiceVersions.xml", nil))
		done <- w.Code
	}()
	select {
	case code := <-done:
		if code != 200 {
			t.Error(code)
		}
	case <-time.After(time.Second):
		t.Error("SDK discovery blocked behind inventory build")
	}
	c.mu.Unlock()
}

func TestClusterPreviewShowsMemoryBeforeApply(t *testing.T) {
	c := newCtl(t, small(t), "", "preview")
	p, err := c.TaskPreview("add-cluster", json.RawMessage(`{"dc":"dc-01","hosts":61,"vms":23,"vsan":"ESA","count":3}`), Caller{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range p.Sum {
		if strings.Contains(item.T, "896 MiB") && strings.Contains(item.T, "4,213 VMs") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing sizing in preview: %+v", p.Sum)
	}
	if len(c.applied().topo.Clusters()) != 1 {
		t.Fatal("preview applied the change")
	}
}

// v0.7.1 kept the console's scenario and the matching identities in separate files.
func TestLegacyStateKeepsRegistryOnMigration(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Scenario: scenario.Phase1("baseline-layout"), SourceHash: "migration", DataDir: dir}
	sc := scenario.Phase1("legacy-layout")
	sc.Defaults.Hosts++
	path := filepath.Join(dir, "registry.json")
	reg, err := registry.Open(path, sc.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	reg.Serial("retained/placeholder")
	legacy, err := sim.New(sim.Options{Topology: topology.Generate(sc, reg), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	old := legacy.Clusters[0]
	oldUUID := legacy.Topology.InstanceUUID
	legacy.Close()
	if err := reg.Save(); err != nil {
		t.Fatal(err)
	}
	changed := TimelineEntry{At: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), Text: "Replaced the environment."}
	state, err := json.Marshal(map[string]any{
		"version": 3, "appliedAt": changed.At, "source": opts.SourceHash,
		"scenario": Strip(sc), "timeline": []TimelineEntry{changed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "console.json"), state, 0600); err != nil {
		t.Fatal(err)
	}

	for _, phase := range []string{"upgrade", "restart_from_combined_state"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "restart_from_combined_state" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			c, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			r := c.applied()
			if r.sc.Seed != sc.Seed || r.sc.Defaults.Hosts != sc.Defaults.Hosts || r.version != 3 || !slices.Contains(c.History(), changed) {
				t.Fatal("the saved scenario or history was lost")
			}
			got := r.sim.Clusters[0]
			if !c.reg.Has("retained/placeholder") || r.topo.InstanceUUID != oldUUID || got.Ref != old.Ref ||
				!slices.Equal(got.Hosts, old.Hosts) || !slices.Equal(got.VMs, old.VMs) {
				t.Fatal("inventory identities changed")
			}
			st, err := loadState(c.statePath())
			if err != nil || st == nil || st.Format != 1 || len(st.Registry) == 0 {
				t.Fatalf("scenario and registry were not saved together: %v", err)
			}
		})
	}
}

func TestDamagedConsoleRegistryPointsToPreviousGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "console.json")
	state := []byte(`{"format":1,"registry":{"version":1,"entries":null}}`)
	if err := os.WriteFile(path, state, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Scenario: scenario.Phase1("saved-layout"), DataDir: dir, Regenerate: true})
	if c != nil {
		c.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "null entries") || !strings.Contains(err.Error(), "console.json.previous") {
		t.Fatalf("startup error did not explain recovery: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, state) {
		t.Fatalf("startup changed the damaged state: %v", err)
	}
}

func TestStartupRemovesAbandonedStateTemps(t *testing.T) {
	dir := t.TempDir()
	staged := []string{".console-42.tmp", ".console-42.tmp.previous"}
	nearby := ".console-manual.tmp"
	for _, name := range append(staged, nearby) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := New(Options{Scenario: scenario.Phase1("saved-layout"), DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, name := range staged {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("staging file %s remains after startup: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, nearby)); err != nil {
		t.Fatalf("startup removed the nearby file: %v", err)
	}
}

func obstructPreviousState(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "console.json.previous")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConsoleSaveFailureKeepsPreviousGeneration(t *testing.T) {
	for _, name := range []string{"restart", "retry"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{Scenario: scenario.Phase1("previous-layout"), SourceHash: "seed-save", DataDir: dir, AnyLogin: true}
			c, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			oldUUID := c.applied().topo.InstanceUUID
			before, err := os.ReadFile(c.statePath())
			if err != nil {
				t.Fatal(err)
			}
			// Fail publication of the new state while the old generation
			// can still be read.
			fault := obstructPreviousState(t, dir)
			r, err := c.TaskRun("replace-everything", replaceRaw(t, c, "replacement-layout"), nil, true, Caller{})
			if err != nil || r.Outcome == nil || c.unsaved == "" || c.applied().topo.InstanceUUID == oldUUID {
				t.Fatalf("replacement did not serve in memory and report unsaved state: %+v %v", r, err)
			}
			if after, err := os.ReadFile(c.statePath()); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("failed publication changed the previous state: %v", err)
			}
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			wantSeed, wantUUID := opts.Scenario.Seed, oldUUID
			if name == "retry" {
				c.SetPaused(true)
				if c.unsaved != "" {
					t.Fatalf("retry did not commit: %s", c.unsaved)
				}
				if previous, err := os.ReadFile(fault); err != nil || !bytes.Equal(before, previous) {
					t.Fatalf("retry did not retain the previous generation: %v", err)
				}
				wantSeed, wantUUID = c.applied().sc.Seed, c.applied().topo.InstanceUUID
			}
			c.Close()
			again, err := New(opts)
			if err != nil {
				t.Fatalf("restart after a failed console save: %v", err)
			}
			defer again.Close()
			if again.reg.Seed() != wantSeed || again.applied().sc.Seed != wantSeed || again.applied().topo.InstanceUUID != wantUUID {
				t.Fatal("restart did not load the expected scenario and identities")
			}
		})
	}
}
