package sim

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// rightsizingSim is lifeScenario's two clusters with a share of every role
// and one pinned VM.
func rightsizingSim(t *testing.T) *Simulator {
	t.Helper()
	sc := lifeScenario(t)
	sc.Defaults.Host.Threads = 32
	sc.Defaults.VMs.Rightsizing = &scenario.Rightsizing{Idle: 15, PoweredOff: 15, Oversized: 15, Undersized: 15, OldSnapshots: 15}
	sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", VMRoles: map[int]string{1: scenario.RoleUndersized}}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	return lifeSim(t, sc, registry.InMemory(sc.Seed))
}

// Each role shows what capacity tools look for, in the inventory and in the
// performance values; VMs without a role are as built.
func TestRightsizingRolesInInventoryAndPerformance(t *testing.T) {
	s := rightsizingSim(t)
	l := s.Life()
	ctx := l.as("")
	now := s.Env.Now()
	samples := readPerformanceState(ctx).sample(s.Topology.TelemetrySeed, now)
	seen := map[string]int{}
	for _, refs := range s.Clusters {
		off := 0
		for i, vm := range refs.Cluster.VMs {
			obj := l.reg.Get(refs.VMs[i]).(*simulator.VirtualMachine)
			var cpus, mem int32
			var state types.VirtualMachinePowerState
			var snap *types.VirtualMachineSnapshotInfo
			var files []types.VirtualMachineFileLayoutExFileInfo
			var committed int64
			ctx.WithLock(obj, func() {
				cpus, mem, state, snap = obj.Config.Hardware.NumCPU, obj.Config.Hardware.MemoryMB, obj.Runtime.PowerState, obj.Snapshot
				if obj.LayoutEx != nil {
					files = obj.LayoutEx.File
				}
				if obj.Summary.Storage != nil {
					committed = obj.Summary.Storage.Committed
				}
			})
			if int(cpus) != vm.CPUs || int(mem) != vm.MemoryMB {
				t.Errorf("%s: configured %d vCPU %d MB, topology says %d %d", vm.Name, cpus, mem, vm.CPUs, vm.MemoryMB)
			}
			if obj.Config.CreateDate == nil || !obj.Config.CreateDate.Equal(vm.Created) || !vm.Created.Before(now.AddDate(0, 0, -30)) {
				t.Errorf("%s: created %v, topology says %v", vm.Name, obj.Config.CreateDate, vm.Created)
			}
			if obj.Runtime.MaxCpuUsage != int32(vm.CPUs)*cpuMhz {
				t.Errorf("%s: maxCpuUsage %d", vm.Name, obj.Runtime.MaxCpuUsage)
			}
			w := samples[refs.VMs[i]]
			seen[vm.Role]++
			switch vm.Role {
			case scenario.RolePoweredOff:
				off++
				if state != types.VirtualMachinePowerStatePoweredOff || w.cpu != 0 || w.memory != 0 || !l.off[refs.Cluster.Key][vm.Name] {
					t.Errorf("%s powered off: state %s, cpu %d, memory %d, Activity knows it is off: %v", vm.Name, state, w.cpu, w.memory, l.off[refs.Cluster.Key][vm.Name])
				}
			case scenario.RoleIdle:
				if w.cpu >= 100 || w.memory > int64(vm.MemoryMB)/5 || w.read+w.write > 10 {
					t.Errorf("%s idle: %d MHz, %d MB, %d KBps disk", vm.Name, w.cpu, w.memory, w.read+w.write)
				}
			case scenario.RoleOversized:
				if w.cpu*10 > w.cpuCap || w.memory*4 > w.memCap {
					t.Errorf("%s oversized: %d of %d MHz, %d of %d MB", vm.Name, w.cpu, w.cpuCap, w.memory, w.memCap)
				}
			case scenario.RoleUndersized:
				if w.demand < w.cpuCap*9/10 || w.memory*10 < w.memCap*9 || w.balloon == 0 || w.swapped == 0 || w.ready*100 < 8*20000*w.vcpus {
					t.Errorf("%s undersized: demand %d of %d MHz, %d of %d MB, balloon %d swapped %d, ready %d ms", vm.Name, w.demand, w.cpuCap, w.memory, w.memCap, w.balloon, w.swapped, w.ready)
				}
			case scenario.RoleOldSnapshot:
				// the snapshot is what to reclaim; the VM's size fits its load
				if w.memory*100 < w.memCap*60 || w.demand*100 > w.cpuCap*95 {
					t.Errorf("%s old snapshot: %d of %d MHz, %d of %d MB: not a right-sized load", vm.Name, w.demand, w.cpuCap, w.memory, w.memCap)
				}
				if snap == nil || len(snap.RootSnapshotList) != 1 {
					t.Fatalf("%s has no old snapshot", vm.Name)
				}
				taken := snap.RootSnapshotList[0]
				if age := now.Sub(taken.CreateTime); age < vm.SnapshotAge-time.Second || age > vm.SnapshotAge+time.Second || taken.Name != vm.SnapshotName {
					t.Errorf("%s snapshot %q is %v old, want %v", vm.Name, taken.Name, age, vm.SnapshotAge)
				}
				sized := false
				for _, f := range files {
					sized = sized || f.Size == vm.OldSnapshotBytes
				}
				if !sized {
					t.Errorf("%s: no snapshot file of %d bytes in layoutEx", vm.Name, vm.OldSnapshotBytes)
				}
				// the storage model counts the snapshot, so the datastore does too
				if want, _, _ := topology.VMStorage(vm); vm.SnapshotBytes() != vm.OldSnapshotBytes || committed != want {
					t.Errorf("%s: storage model has a %d byte snapshot, VM commits %d of %d", vm.Name, vm.SnapshotBytes(), committed, want)
				}
			case "":
				if state != types.VirtualMachinePowerStatePoweredOn || snap != nil {
					t.Errorf("%s as built: %s, snapshot %v", vm.Name, state, snap != nil)
				}
			}
		}
		sum := l.reg.Get(refs.Ref).(*simulator.ClusterComputeResource).Summary.(*types.ClusterComputeResourceSummary)
		if int(sum.UsageSummary.PoweredOffVmCount) != off {
			t.Errorf("%s: summary counts %d powered-off VMs, %d are", refs.Cluster.Key, sum.UsageSummary.PoweredOffVmCount, off)
		}
	}
	for _, role := range append([]string{""}, scenario.Roles...) {
		if seen[role] == 0 {
			t.Errorf("no VM with role %q among %v", role, seen)
		}
	}
	if vm := s.Clusters[0].Cluster.VMs[0]; vm.Role != scenario.RoleUndersized {
		t.Errorf("pinned VM %s has role %q", vm.Name, vm.Role)
	}
}

// Activity powers off, removes and backs up only VMs without a role, so a
// role lasts while Activity runs.
func TestActivityLeavesRoleVMsAlone(t *testing.T) {
	s := rightsizingSim(t)
	l := s.Life()
	for _, refs := range s.Clusters {
		key := refs.Cluster.Key
		role := map[string]string{}
		for _, vm := range refs.Cluster.VMs {
			role[vm.Name] = vm.Role
		}
		if got := len(l.VMNames(key)); got != len(refs.Cluster.VMs) {
			t.Errorf("%s: VMNames returned %d of %d VMs", key, got, len(refs.Cluster.VMs))
		}
		for _, name := range l.BackupVMNames(key) {
			if role[name] != "" {
				t.Errorf("backups would snapshot %s (%s)", name, role[name])
			}
		}
		for pick := uint64(0); pick < 6; pick++ {
			if name := l.PowerOff(key, pick*7919); name != "" && role[name] != "" {
				t.Fatalf("Activity powered off %s (%s)", name, role[name])
			}
		}
		for pick := uint64(0); pick < 3; pick++ {
			name, err := l.RemoveVM(key, pick*104729)
			if err != nil {
				t.Fatal(err)
			}
			if role[name] != "" {
				t.Fatalf("Activity removed %s (%s)", name, role[name])
			}
		}
	}
	// the saved Activity state holds what Activity powered off, not the VMs
	// built powered off
	built := map[string]bool{}
	for _, refs := range s.Clusters {
		for _, vm := range refs.Cluster.VMs {
			if vm.Role == scenario.RolePoweredOff {
				built[vm.Key] = true
			}
		}
	}
	for _, k := range l.Snapshot().Off {
		if built[k] {
			t.Errorf("saved state powers %s off again on restore", k)
		}
	}
}

// Over a whole day, an undersized VM wants more than it has, by an amount
// that changes, so a projection lands above its size; a VM without a role in
// a cluster that gives roles carries a load its size fits.
func TestRightsizingLoadsOverADay(t *testing.T) {
	s := rightsizingSim(t)
	ctx := s.Life().as("")
	st := readPerformanceState(ctx)
	start := s.Env.Now()
	type span struct{ lo, hi, sum, n int64 }
	add := func(sp *span, v int64) {
		if sp.n == 0 || v < sp.lo {
			sp.lo = v
		}
		sp.hi = max(sp.hi, v)
		sp.sum += v
		sp.n++
	}
	under, fit := map[string]*[3]span{}, map[string]*[2]span{}
	caps := map[string][2]int64{}
	for i := 0; i < 24*12; i++ { // every 5 minutes for a day
		w := st.sample(s.Topology.TelemetrySeed, start.Add(time.Duration(i)*5*time.Minute))
		for _, refs := range s.Clusters {
			for j, vm := range refs.Cluster.VMs {
				v := w[refs.VMs[j]]
				caps[vm.Name] = [2]int64{v.cpuCap, v.memCap}
				switch {
				case vm.Role == scenario.RoleUndersized:
					if under[vm.Name] == nil {
						under[vm.Name] = &[3]span{}
					}
					add(&under[vm.Name][0], v.demand)
					add(&under[vm.Name][1], v.memory)
					add(&under[vm.Name][2], v.read)
				case vm.RightSized:
					if fit[vm.Name] == nil {
						fit[vm.Name] = &[2]span{}
					}
					add(&fit[vm.Name][0], v.cpu)
					add(&fit[vm.Name][1], v.memory)
				}
			}
		}
	}
	if len(under) == 0 || len(fit) == 0 {
		t.Fatalf("%d undersized and %d right-sized VMs", len(under), len(fit))
	}
	for name, sp := range under {
		c := caps[name]
		if sp[0].hi*100 < c[0]*115 || sp[0].hi-sp[0].lo < c[0]/10 || sp[1].hi < c[1] || sp[2].lo < 20000 {
			t.Errorf("%s undersized: demand %d..%d of %d MHz, memory up to %d of %d MB, paging from %d KBps", name, sp[0].lo, sp[0].hi, c[0], sp[1].hi, c[1], sp[2].lo)
		}
	}
	for name, sp := range fit {
		c := caps[name]
		avg, peak := sp[0].sum*100/sp[0].n/c[0], sp[0].hi*100/c[0]
		mem := sp[1].hi * 100 / c[1]
		if avg < 45 || avg > 65 || peak < 70 || peak > 85 || mem < 85 || mem > 90 {
			t.Errorf("%s right-sized: CPU average %d%%, peak %d%%, memory up to %d%%", name, avg, peak, mem)
		}
	}
}

// Several undersized VMs on a small host never push mem.consumed,
// mem.capacity.usage or host quickStats past the host's 16,000 MiB, while
// unmet guest demand stays visible through balloon and swap counters.
func TestUndersizedVMsFitHostMemoryBudget(t *testing.T) {
	s := workloadFixture()
	h := s.hosts[0]
	for _, n := range s.nodes {
		if n.ref.Type == "VirtualMachine" {
			n.role = scenario.RoleUndersized
		}
	}
	counter := func(name string) types.PerfCounterInfo {
		return types.PerfCounterInfo{
			GroupInfo: &types.ElementDescription{Key: "mem"},
			NameInfo:  &types.ElementDescription{Key: name},
		}
	}
	cConsumed := counter("consumed")
	cCapUsage := counter("capacity.usage")
	cBalloon := counter("vmmemctl")
	cSwapUsed := counter("swapused")
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	for hour := 0; hour < 24; hour++ {
		at := start.Add(time.Duration(hour) * time.Hour)
		frame := s.sample("test", at)
		var sum, askedSum int64
		for ref, w := range frame {
			if ref.Type != "VirtualMachine" {
				continue
			}
			sum += w.memory
			asked := vmWorkload("test", s.nodes[ref], at, 1, 1)
			askedSum += asked.memory
			if w.activeMemory != w.memory*93/100 {
				t.Fatalf("%s at %s: active memory %d, want 93%% of %d", ref.Value, at.Format("15:04"), w.activeMemory, w.memory)
			}
			if unmet := asked.memory - w.memory; unmet > 0 && w.balloon+w.swapped < unmet {
				t.Fatalf("%s at %s: unmet demand %d MB lost by cap (balloon %d + swapped %d)",
					ref.Value, at.Format("15:04"), unmet, w.balloon, w.swapped)
			}
		}
		hw := frame[h]
		hn := s.nodes[h]
		if sum > hw.memCap || hw.memory > hw.memCap {
			t.Fatalf("at %s: undersized VMs sum to %d MB (host %d MB) on a %d MB host", at.Format("15:04"), sum, hw.memory, hw.memCap)
		}
		if sum != hw.memory || sum == 0 {
			t.Fatalf("at %s: host memory %d MB, VM sum %d MB", at.Format("15:04"), hw.memory, sum)
		}
		consumed, ok1 := valueAt(cConsumed, hn, hw)
		capUsage, ok2 := valueAt(cCapUsage, hn, hw)
		balloon, ok3 := valueAt(cBalloon, hn, hw)
		swapUsed, ok4 := valueAt(cSwapUsed, hn, hw)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			t.Fatalf("at %s: host memory counter lookup failed (%v %v %v %v)", at.Format("15:04"), ok1, ok2, ok3, ok4)
		}
		maxKB := hw.memCap * 1024
		if consumed > maxKB || capUsage > maxKB {
			t.Fatalf("at %s: host mem.consumed=%d KB mem.capacity.usage=%d KB exceed %d KB", at.Format("15:04"), consumed, capUsage, maxKB)
		}
		qs := quickStatsProperty(types.DynamicProperty{Name: "summary.quickStats", Val: types.HostListSummaryQuickStats{}}, hn, hw, at).Val.(types.HostListSummaryQuickStats)
		if int64(qs.OverallMemoryUsage) > hw.memCap {
			t.Fatalf("at %s: host quickStats OverallMemoryUsage=%d MB exceeds %d MB", at.Format("15:04"), qs.OverallMemoryUsage, hw.memCap)
		}
		if unmetKB := (askedSum - hw.memory) * 1024; unmetKB > 0 && balloon+swapUsed < unmetKB {
			t.Fatalf("at %s: host unmet demand %d KB not exposed in mem.vmmemctl (%d KB) + mem.swapused (%d KB)",
				at.Format("15:04"), unmetKB, balloon, swapUsed)
		}
	}
}

// A VM Activity adds is made now; the builder's VMs were made long ago.
func TestActivityAddedVMIsNew(t *testing.T) {
	s := rightsizingSim(t)
	l := s.Life()
	key := s.Clusters[0].Cluster.Key
	name, _, err := l.AddVM(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx := l.as("")
	refs := s.Clusters[0]
	for _, ref := range refs.VMs {
		obj := l.reg.Get(ref).(*simulator.VirtualMachine)
		var n string
		var created *time.Time
		ctx.WithLock(obj, func() { n, created = obj.Name, obj.Config.CreateDate })
		if n == name {
			if created == nil || l.now().Sub(*created) > time.Minute {
				t.Fatalf("%s added by Activity reports creation at %v, now is %v", name, created, l.now())
			}
			return
		}
	}
	t.Fatalf("added VM %s not found", name)
}

// Cluster summary demand uses powered-on VMs' real configured sizes and
// skips powered-off VMs, both at build and after Activity changes power.
func TestClusterSummaryDemandFollowsConfiguredSizesAndPower(t *testing.T) {
	s := rightsizingSim(t)
	l := s.Life()
	for _, refs := range s.Clusters {
		var wantCPU, wantMem int32
		for _, vm := range refs.Cluster.VMs {
			if vm.Role == scenario.RolePoweredOff {
				continue
			}
			wantCPU += int32(vm.CPUs) * 450
			wantMem += int32(vm.MemoryMB)
		}
		sum := l.reg.Get(refs.Ref).(*simulator.ClusterComputeResource).Summary.(*types.ClusterComputeResourceSummary)
		if sum.UsageSummary.CpuDemandMhz != wantCPU || sum.UsageSummary.MemDemandMB != wantMem {
			t.Errorf("%s: summary demand %d MHz / %d MB, want %d MHz / %d MB",
				refs.Cluster.Key, sum.UsageSummary.CpuDemandMhz, sum.UsageSummary.MemDemandMB, wantCPU, wantMem)
		}
	}

	refs := s.Clusters[0]
	before := *l.reg.Get(refs.Ref).(*simulator.ClusterComputeResource).Summary.(*types.ClusterComputeResourceSummary).UsageSummary
	name := l.PowerOff(refs.Cluster.Key, 1)
	if name == "" {
		t.Fatal("expected Activity to power off a VM")
	}
	vm := l.vms[refs.Cluster.Key][name].vm
	after := *l.reg.Get(refs.Ref).(*simulator.ClusterComputeResource).Summary.(*types.ClusterComputeResourceSummary).UsageSummary
	if after.CpuDemandMhz != before.CpuDemandMhz-int32(vm.CPUs)*450 || after.MemDemandMB != before.MemDemandMB-int32(vm.MemoryMB) {
		t.Errorf("after powering off %s (%d vCPU, %d MB): demand %d MHz / %d MB, was %d MHz / %d MB",
			name, vm.CPUs, vm.MemoryMB, after.CpuDemandMhz, after.MemDemandMB, before.CpuDemandMhz, before.MemDemandMB)
	}
}

// Turning oldSnapshots on for an existing data directory keeps every
// existing identity unchanged and never overflows a VM's reserved range.
func TestOldSnapshotsPreserveExistingIdentities(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")

	sc := lifeScenario(t)
	sc.Datacenters[0].Clusters = 1
	sc.Defaults.VMs.PerHost = scenario.IntPtr(2)

	reg1, err := registry.Open(regPath, sc.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	s1 := lifeSim(t, sc, reg1)
	type vmID struct {
		ref          types.ManagedObjectReference
		uuid         string
		instanceUUID string
	}
	snapshotIDs := func(s *Simulator) (map[string]types.ManagedObjectReference, map[string]vmID) {
		objs := map[string]types.ManagedObjectReference{}
		vms := map[string]vmID{}
		for _, cl := range s.Clusters {
			objs["cl:"+cl.Cluster.Key] = cl.Ref
			objs["ds:"+cl.Cluster.Key] = cl.Datastore
			for i, h := range cl.Cluster.Hosts {
				objs["host:"+h.Key] = cl.Hosts[i]
			}
			for i, vm := range cl.Cluster.VMs {
				vms[vm.Key] = vmID{ref: cl.VMs[i], uuid: vm.UUID, instanceUUID: vm.InstanceUUID}
			}
		}
		return objs, vms
	}
	objsBefore, vmsBefore := snapshotIDs(s1)
	if err := reg1.Save(); err != nil {
		t.Fatal(err)
	}
	s1.Close()

	// Restart on the same data directory with oldSnapshots enabled.
	sc2 := lifeScenario(t)
	sc2.Datacenters[0].Clusters = 1
	sc2.Defaults.VMs.PerHost = scenario.IntPtr(2)
	sc2.Defaults.VMs.Rightsizing = &scenario.Rightsizing{OldSnapshots: 100}
	if err := sc2.Validate(); err != nil {
		t.Fatal(err)
	}
	reg2, err := registry.Open(regPath, sc2.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := New(Options{Topology: topology.Generate(sc2, reg2), Registry: reg2, Now: func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatalf("restart with oldSnapshots failed: %v", err)
	}
	defer s2.Close()

	objsAfter, vmsAfter := snapshotIDs(s2)
	if !reflect.DeepEqual(objsBefore, objsAfter) {
		t.Errorf("cluster/host/datastore refs changed: before %v, after %v", objsBefore, objsAfter)
	}
	if !reflect.DeepEqual(vmsBefore, vmsAfter) {
		t.Errorf("VM identities changed: before %v, after %v", vmsBefore, vmsAfter)
	}
	ctx := s2.model.Service.Context
	for _, cl := range s2.Clusters {
		for i, vm := range cl.Cluster.VMs {
			obj := ctx.Map.Get(cl.VMs[i]).(*simulator.VirtualMachine)
			if obj.Snapshot == nil || len(obj.Snapshot.RootSnapshotList) != 1 {
				t.Errorf("%s has no old snapshot after restart", vm.Name)
			}
		}
	}
}

// Activity adding a VM with the oldSnapshot role rebuilds cleanly even when
// the cluster's first VM has no snapshot (and so sets vmRefSpan without one).
func TestActivityAddOldSnapshotVMRebuilds(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")

	makeSc := func(added []int) *scenario.Scenario {
		sc := lifeScenario(t)
		sc.Datacenters[0].Clusters = 1
		sc.Defaults.VMs.PerHost = scenario.IntPtr(2)
		sc.Defaults.VMs.Rightsizing = &scenario.Rightsizing{OldSnapshots: 100}
		sc.Clusters = []scenario.ClusterOverride{{
			Key:      "dc-01/cluster-01",
			VMRoles:  map[int]string{1: scenario.RoleNormal},
			AddedVMs: added,
		}}
		if err := sc.Validate(); err != nil {
			t.Fatal(err)
		}
		return sc
	}

	sc1 := makeSc(nil)
	reg1, err := registry.Open(regPath, sc1.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	s1 := lifeSim(t, sc1, reg1)
	l := s1.Life()
	var addedNum int
	l.VMAdded = func(_ string, n int) { addedNum = n }
	key := s1.Clusters[0].Cluster.Key
	name, _, err := l.AddVM(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	addedBefore := l.vms[key][name]
	if addedBefore == nil || addedBefore.vm.Role != scenario.RoleOldSnapshot {
		t.Fatalf("added VM %s: got %+v, want oldSnapshot role", name, addedBefore)
	}
	addedObj := l.reg.Get(addedBefore.ref).(*simulator.VirtualMachine)
	if addedObj.Snapshot == nil || len(addedObj.Snapshot.RootSnapshotList) != 1 {
		t.Fatalf("added VM %s missing old snapshot before rebuild", name)
	}
	snapBefore := addedObj.Snapshot.RootSnapshotList[0].Snapshot
	if err := reg1.Save(); err != nil {
		t.Fatal(err)
	}
	s1.Close()

	// Rebuild on the same registry with the added VM recorded.
	sc2 := makeSc([]int{addedNum})
	reg2, err := registry.Open(regPath, sc2.Seed, false)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := New(Options{Topology: topology.Generate(sc2, reg2), Registry: reg2, Now: func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatalf("rebuild after adding oldSnapshot VM failed: %v", err)
	}
	defer s2.Close()

	ctx := s2.model.Service.Context
	var found bool
	for i, vm := range s2.Clusters[0].Cluster.VMs {
		if vm.Name == name {
			found = true
			if s2.Clusters[0].VMs[i] != addedBefore.ref || vm.UUID != addedBefore.vm.UUID {
				t.Errorf("added VM identity changed on rebuild: ref %v/%v uuid %s/%s",
					addedBefore.ref, s2.Clusters[0].VMs[i], addedBefore.vm.UUID, vm.UUID)
			}
			obj := ctx.Map.Get(s2.Clusters[0].VMs[i]).(*simulator.VirtualMachine)
			if obj.Snapshot == nil || len(obj.Snapshot.RootSnapshotList) != 1 {
				t.Errorf("rebuilt added VM %s missing old snapshot", vm.Name)
			} else if got := obj.Snapshot.RootSnapshotList[0].Snapshot; got != snapBefore {
				t.Errorf("rebuilt added VM %s snapshot MoRef changed: before %v, after %v", vm.Name, snapBefore, got)
			}
		}
	}
	if !found {
		t.Fatalf("added VM %s not found after rebuild", name)
	}
}

// Old snapshot MoRefs stay stable across any number of restarts with Activity
// adding and removing VMs in between, and are never reused by another VM.
func TestOldSnapshotMoRefsStableAcrossActivityAndRestarts(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.json")

	added := map[string][]int{}
	removed := map[string][]int{}
	makeSc := func() *scenario.Scenario {
		sc := lifeScenario(t)
		sc.Defaults.Hosts = 3
		sc.Defaults.VMs.PerHost = scenario.IntPtr(3)
		sc.Defaults.VMs.Rightsizing = &scenario.Rightsizing{OldSnapshots: 40}
		for _, key := range []string{"dc-01/cluster-01", "dc-01/cluster-02"} {
			if len(added[key]) > 0 || len(removed[key]) > 0 {
				sc.Clusters = append(sc.Clusters, scenario.ClusterOverride{
					Key:        key,
					AddedVMs:   append([]int(nil), added[key]...),
					RemovedVMs: append([]int(nil), removed[key]...),
				})
			}
		}
		if err := sc.Validate(); err != nil {
			t.Fatal(err)
		}
		return sc
	}

	snapRefs := func(s *Simulator) map[string]types.ManagedObjectReference {
		ctx := s.model.Service.Context
		out := map[string]types.ManagedObjectReference{}
		for _, cl := range s.Clusters {
			for _, vm := range cl.Cluster.LiveVMs() {
				if vm.Role != scenario.RoleOldSnapshot {
					continue
				}
				lv := s.Life().vms[cl.Cluster.Key][vm.Name]
				obj := ctx.Map.Get(lv.ref).(*simulator.VirtualMachine)
				if obj.Snapshot == nil || len(obj.Snapshot.RootSnapshotList) != 1 {
					t.Fatalf("%s missing old snapshot", vm.Key)
				}
				out[vm.Key] = obj.Snapshot.RootSnapshotList[0].Snapshot
			}
		}
		return out
	}

	ownerOf := map[types.ManagedObjectReference]string{}
	recordAndCheckUnique := func(stage string, snaps map[string]types.ManagedObjectReference) {
		t.Helper()
		for vmKey, ref := range snaps {
			if prev, ok := ownerOf[ref]; ok && prev != vmKey {
				t.Fatalf("%s: snapshot MoRef %v moved from %s to %s", stage, ref, prev, vmKey)
			}
			ownerOf[ref] = vmKey
		}
	}

	openSim := func() (*Simulator, *registry.Registry) {
		sc := makeSc()
		reg, err := registry.Open(regPath, sc.Seed, false)
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(Options{Topology: topology.Generate(sc, reg), Registry: reg, Now: func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		l := s.Life()
		l.VMAdded = func(cl string, n int) { added[cl] = append(added[cl], n) }
		l.VMRemoved = func(cl string, n int) { removed[cl] = append(removed[cl], n) }
		return s, reg
	}

	// Start, add 8 VMs and remove 2 VMs with Activity, then restart.
	s1, reg1 := openSim()
	initial := snapRefs(s1)
	if len(initial) == 0 {
		t.Fatal("no initial old snapshots")
	}
	recordAndCheckUnique("initial", initial)
	keys := []string{"dc-01/cluster-01", "dc-01/cluster-02"}
	for i := 0; i < 8; i++ {
		if _, _, err := s1.Life().AddVM(keys[i%2], uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := s1.Life().RemoveVM(keys[i%2], uint64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	beforeRestart1 := snapRefs(s1)
	if len(beforeRestart1) <= len(initial) {
		t.Fatalf("expected Activity to add at least one oldSnapshot VM (had %d, now %d)", len(initial), len(beforeRestart1))
	}
	recordAndCheckUnique("before restart 1", beforeRestart1)
	if err := reg1.Save(); err != nil {
		t.Fatal(err)
	}
	s1.Close()

	// Restart 1: every old snapshot MoRef must match beforeRestart1.
	s2, reg2 := openSim()
	afterRestart1 := snapRefs(s2)
	recordAndCheckUnique("after restart 1", afterRestart1)
	if !reflect.DeepEqual(beforeRestart1, afterRestart1) {
		t.Fatalf("snapshot MoRefs changed on restart 1:\nbefore: %v\nafter:  %v", beforeRestart1, afterRestart1)
	}

	// More Activity adds and removes, then Restart 2.
	for i := 0; i < 4; i++ {
		if _, _, err := s2.Life().AddVM(keys[i%2], uint64(i+10)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s2.Life().RemoveVM(keys[0], 99); err != nil {
		t.Fatal(err)
	}
	beforeRestart2 := snapRefs(s2)
	recordAndCheckUnique("before restart 2", beforeRestart2)
	if err := reg2.Save(); err != nil {
		t.Fatal(err)
	}
	s2.Close()

	// Restart 2: every old snapshot MoRef must still match beforeRestart2.
	s3, _ := openSim()
	defer s3.Close()
	afterRestart2 := snapRefs(s3)
	recordAndCheckUnique("after restart 2", afterRestart2)
	if !reflect.DeepEqual(beforeRestart2, afterRestart2) {
		t.Fatalf("snapshot MoRefs changed on restart 2:\nbefore: %v\nafter:  %v", beforeRestart2, afterRestart2)
	}
}
