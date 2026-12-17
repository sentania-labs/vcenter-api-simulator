package control

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// colliding is one cluster of four hosts and three VMs each, of which VM 5
// was removed and keeps its reservation.
func colliding(t *testing.T) *scenario.Scenario {
	t.Helper()
	s := scenario.Phase1("colliding")
	s.Auth.Users = []scenario.User{{Name: "administrator@vsphere.local", Password: "first-password"}}
	s.Defaults.VMs.PerHost = scenario.IntPtr(3)
	s.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", RemovedVMs: []int{5}}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// oldRegistry writes, as registry.json in dir, the registry a build before
// v0.6.0 left behind: VM 12 reserved the very range of removed VM 5, and
// VM 9 a range staggered by one against VM 2's. It returns the reference
// each VM was served by that build: from its range, as every build makes
// a VM, after the vcsim counter steps that precede it.
func oldRegistry(t *testing.T, dir string) (map[string]string, registry.MorefRange) {
	t.Helper()
	whole := colliding(t)
	whole.Clusters = nil
	reg, err := registry.Open(filepath.Join(dir, "registry.json"), whole.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	built, err := sim.New(sim.Options{Topology: topology.Generate(whole, reg), Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	vms := built.Clusters[0].Cluster.VMs
	refs := built.Clusters[0].VMs
	serial := func(n int) int { return vms[n-1].Serial }
	rng := func(n int) registry.MorefRange { r, _ := reg.MorefRange(serial(n)); return r }
	offset := int64(refNumber(t, refs[0].Value)) - rng(1).Start
	built.Close()

	removed := rng(5)
	reg.SetMorefRange(serial(12), removed)
	reg.SetMorefRange(serial(9), registry.MorefRange{Start: rng(2).Start + 1, End: rng(2).End + 1})
	if err := reg.Save(); err != nil {
		t.Fatal(err)
	}
	served := map[string]string{}
	for i, vm := range vms {
		if i+1 != 5 {
			served[vm.Name] = fmt.Sprintf("vm-%d", rng(i+1).Start+offset)
		}
	}
	return served, removed
}

func refNumber(t *testing.T, ref string) int {
	t.Helper()
	n, err := strconv.Atoi(ref[strings.LastIndexByte(ref, '-')+1:])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// State written by a release before v0.6.0 can hold reservations that
// overlap. v0.7.2 refused to start on it. It loads: the two that reserve
// the same references are repaired, the VM in the inventory keeping its
// reference and the removed one moving above every reservation; the
// staggered pair is left as it is, since the old build made two different
// references from it. Nothing else changes, and a second start changes
// nothing at all.
func TestRegistryWithOverlappingReservationsFromAnOlderReleaseLoads(t *testing.T) {
	dir := t.TempDir()
	served, removed := oldRegistry(t, dir)
	path := filepath.Join(dir, "registry.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	c := newCtl(t, colliding(t), dir, "h")
	if moved, built := c.reg.Repaired(); moved != 1 || built != 0 {
		t.Fatalf("repaired %d entries, %d of them built; want the removed VM's alone", moved, built)
	}
	if got := vmRefsOf(c); len(got) != len(served) {
		t.Fatalf("%d VMs served, want %d", len(got), len(served))
	} else {
		for name, ref := range served {
			if got[name] != ref {
				t.Errorf("%s is served as %s; the older release served it as %s", name, got[name], ref)
			}
		}
	}
	gone, ok := c.reg.MorefRange(c.reg.Serial("vm/dc-01/cluster-01/cluster-01-vm-005"))
	if !ok || gone.Start < removed.End || gone.End-gone.Start != removed.End-removed.Start {
		t.Errorf("the removed VM's reservation is %v; want a fresh one of the same size above %d", gone, removed.End)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, original) {
		t.Errorf("the legacy registry, kept as the previous one, was changed: %v", err)
	}
	st, err := loadState(c.statePath())
	if err != nil || st == nil {
		t.Fatalf("the repaired registry was not saved: %v", err)
	}
	repaired, err := registry.Decode(st.Registry, colliding(t).Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := repaired.MorefRange(c.reg.Serial("vm/dc-01/cluster-01/cluster-01-vm-005")); r != gone {
		t.Errorf("the saved registry has %v for the removed VM, not %v", r, gone)
	}
	saved, err := c.reg.Encode()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()

	again := newCtl(t, colliding(t), dir, "h")
	if moved, _ := again.reg.Repaired(); moved != 0 {
		t.Errorf("a second start repaired %d more entries", moved)
	}
	for name, ref := range vmRefsOf(again) {
		if served[name] != ref {
			t.Errorf("after a second start %s is %s, was %s", name, ref, served[name])
		}
	}
	if b, err := again.reg.Encode(); err != nil || !bytes.Equal(b, saved) {
		t.Errorf("a second start changed the registry: %v", err)
	}
}

// A registry damaged in another way is still refused, and left as it was.
func TestDamagedRegistryFromAnOlderReleaseIsStillRefused(t *testing.T) {
	for _, damage := range []struct {
		name string
		do   func([]byte) []byte
		want string
	}{
		{"truncated", func(b []byte) []byte { return b[:len(b)/2] }, "registry"},
		{"wrong_seed", func(b []byte) []byte { return bytes.Replace(b, []byte(`"colliding"`), []byte(`"another"`), 1) }, "seed"},
		{"wrong_high_water", func(b []byte) []byte {
			i := bytes.Index(b, []byte(`"morefHigh": `)) + len(`"morefHigh": `)
			j := i + bytes.IndexAny(b[i:], ",\n}")
			return append(append(b[:i:i], '1'), b[j:]...)
		}, "high-water"},
		{"no_room_to_repair", func(b []byte) []byte {
			i := bytes.Index(b, []byte(`"morefHigh": `)) + len(`"morefHigh": `)
			j := i + bytes.IndexAny(b[i:], ",\n}")
			return append(append(b[:i:i], strconv.FormatInt(math.MaxInt64-1, 10)...), b[j:]...)
		}, "high-water"},
	} {
		t.Run(damage.name, func(t *testing.T) {
			dir := t.TempDir()
			oldRegistry(t, dir)
			path := filepath.Join(dir, "registry.json")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			b = damage.do(b)
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := New(Options{Scenario: colliding(t), SourceHash: "h", DataDir: dir})
			if c != nil {
				c.Close()
			}
			if err == nil || !strings.Contains(err.Error(), damage.want) {
				t.Fatalf("started on a damaged registry: %v", err)
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, b) {
				t.Errorf("the damaged registry was changed: %v", err)
			}
		})
	}
}
