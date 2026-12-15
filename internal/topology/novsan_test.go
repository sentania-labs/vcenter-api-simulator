package topology

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

func TestNoVSANTopology(t *testing.T) {
	sc, err := scenario.Load("../../examples/scenarios/nfs-only.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := registry.InMemory(sc.Seed)
	cl := Generate(sc, r).Clusters()[0]
	if cl.VSAN() || cl.PrimaryOnline() || cl.Datastore != "" || cl.VsanUUID != "" || cl.StatsUUID != "" ||
		cl.PolicyUUID != "" || cl.ContainerID != "" || cl.Dedup || cl.Compression ||
		VsanCapacity(cl) != 0 || VsanUsed(cl) != 0 || VsanUncommitted(cl) != 0 {
		t.Fatalf("cluster has vSAN state: %+v", cl)
	}
	if !slices.Equal(cl.VMDatastores, []string{"nfs-gold"}) || len(cl.Hosts) != 2 || len(cl.VMs) != 4 {
		t.Fatalf("unexpected cluster shape: %+v", cl)
	}
	for _, h := range cl.Hosts {
		if h.NodeUUID != "" || h.DiskGroupUUID != "" || h.VsanVmknic != "" || h.VsanIP != "" || len(h.Worlds) != 0 {
			t.Fatalf("host has vSAN state: %+v", h)
		}
		if len(h.Devices) != 1 || h.Devices[0].Claimed || h.Devices[0].VsanUUID != "" || h.Devices[0].VMFSUUID == "" || len(h.Pnics) != 2 {
			t.Fatalf("host lost local storage or uplinks: %+v", h)
		}
	}
	for _, key := range r.Keys() {
		if strings.Contains(key, "/claimed") {
			t.Fatalf("registered a claimed device: %q", key)
		}
	}
	const wantDiskKB = 204 << 20 // 80% of 1 TiB of free space divided among four disks
	for _, vm := range cl.VMs {
		if vm.Datastore != "nfs-gold" || len(vm.Disks) != 1 || vm.Disks[0].CapacityKB != wantDiskKB {
			t.Fatalf("VM storage is wrong: %+v, disks %+v", vm, vm.Disks)
		}
	}
	store := cl.Datacenter.NFS[0].Spec
	used, _ := DatastoreUsage(store.Capacity, store.Capacity-store.FreeSpace, cl.VMs)
	if want := int64((1024 + 408) << 30); used != want {
		t.Errorf("NFS used bytes = %d, want %d", used, want)
	}
}

func TestVMDatastorePlacement(t *testing.T) {
	sc, err := scenario.Parse([]byte(`
seed: placement
datacenters:
  - name: dc
    clusters: 1
    nfs:
      - {name: silver, remoteHost: nfs.sim.invalid, remotePath: /silver, capacity: 2251799813685248, freeSpace: 1125899906842624}
      - {name: gold, remoteHost: nfs.sim.invalid, remotePath: /gold, capacity: 2251799813685248, freeSpace: 2251799813685248}
      - {name: bronze, remoteHost: nfs.sim.invalid, remotePath: /bronze, capacity: 2251799813685248, freeSpace: 2251799813685248}
    iscsi:
      - cluster: dc/cluster-01
        adapters: [{name: adapter, kind: software}]
        targets: [{name: target, address: iscsi.sim.invalid, iqn: iqn.2026-12.invalid.sim:target}]
        luns:
          - {name: lun, target: target, capacity: 4503599627370496, freeSpace: 3377699720527872, paths: [{adapter: adapter, state: active}]}
defaults:
  architecture: none
  vmDatastores: [silver, gold, bronze]
  hosts: 2
  vms: {perHost: 2000, disksPerVM: 2}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := registry.InMemory(sc.Seed)
	build := func(names ...string) *Cluster {
		t.Helper()
		sc.Defaults.VMDatastores = names
		if err := sc.Validate(); err != nil {
			t.Fatal(err)
		}
		return Generate(sc, r).Clusters()[0]
	}
	base := build("silver", "gold", "bronze")
	added := build("silver", "gold", "bronze", "lun")
	removed := build("silver", "bronze", "lun")
	reordered := build("lun", "bronze", "gold", "silver")
	moved := 0
	for i, vm := range base.VMs {
		next := added.VMs[i]
		if vm.Datastore != next.Datastore {
			moved++
			if next.Datastore != "lun" {
				t.Fatalf("%s moved from %s to %s instead of to lun", vm.Key, vm.Datastore, next.Datastore)
			}
		}
		if after := removed.VMs[i].Datastore; after == "gold" || (next.Datastore != "gold" && after != next.Datastore) {
			t.Fatalf("%s moved from %s to %s after removing gold", vm.Key, next.Datastore, after)
		}
		if reordered.VMs[i].Datastore != next.Datastore {
			t.Fatalf("%s moved after reordering the list", vm.Key)
		}
		if vm.Key != next.Key || vm.Serial != next.Serial || vm.UUID != next.UUID ||
			vm.InstanceUUID != next.InstanceUUID || vm.NamespaceUUID != next.NamespaceUUID || !reflect.DeepEqual(vm.Disks, next.Disks) {
			t.Fatalf("%s changed identity or disks after adding a datastore", vm.Key)
		}
	}
	if moved < 880 || moved > 1120 {
		t.Errorf("%d of %d VMs moved on addition, want about one quarter", moved, len(base.VMs))
	}
	if base.DiskKB != 104<<20 || reordered.DiskKB != 314<<20 {
		t.Errorf("disk size should follow the first datastore's free space: NFS = %d KB, iSCSI = %d KB", base.DiskKB, reordered.DiskKB)
	}
	t.Logf("%d/%d VMs moved to the added datastore", moved, len(base.VMs))

	n := added.VMHigh + 1
	live := NewVM(r, added, n)
	sc.Clusters = []scenario.ClusterOverride{{Key: added.Key, AddedVMs: []int{n}}}
	restarted := build("silver", "gold", "bronze", "lun")
	rebuilt := restarted.VMs[len(restarted.VMs)-1]
	if live.Datastore != rebuilt.Datastore || live.Serial != rebuilt.Serial || !reflect.DeepEqual(live.Disks, rebuilt.Disks) {
		t.Fatalf("Activity VM changed storage on restart: %+v -> %+v", live, rebuilt)
	}
}
