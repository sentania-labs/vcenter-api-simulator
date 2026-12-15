package sim_test

import (
	"context"
	"testing"

	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// Every rightsizing role shows its expected values on the VM's
// summary.quickStats property, including balloonedMemory and swappedMemory
// in MB matching the performance counters.
func TestRightsizingQuickStatsPerRole(t *testing.T) {
	sc := scenario.Phase1("rightsizing-quickstats")
	sc.Datacenters[0].Clusters = 2
	sc.Defaults.Hosts = 4
	sc.Defaults.Host.Threads = 32
	sc.Defaults.VMs.PerHost = scenario.IntPtr(5)
	sc.Defaults.VMs.Rightsizing = &scenario.Rightsizing{
		Idle:         15,
		PoweredOff:   15,
		Oversized:    15,
		Undersized:   15,
		OldSnapshots: 15,
	}
	sc.Vary = scenario.Vary{}
	sc.Clusters = []scenario.ClusterOverride{{
		Key: "dc-01/cluster-01",
		VMRoles: map[int]string{
			1: scenario.RoleIdle,
			2: scenario.RolePoweredOff,
			3: scenario.RoleOversized,
			4: scenario.RoleUndersized,
			5: scenario.RoleOldSnapshot,
			6: scenario.RoleNormal,
		},
	}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	e := startTopology(t, topology.Generate(sc, registry.InMemory(sc.Seed)))
	ctx := context.Background()
	pc := property.DefaultCollector(e.client)
	pm := *e.client.ServiceContent.PerfManager

	var perf mo.PerformanceManager
	if err := pc.RetrieveOne(ctx, pm, []string{"perfCounter"}, &perf); err != nil {
		t.Fatal(err)
	}
	keys := map[string]int32{}
	for _, c := range perf.PerfCounter {
		if c.RollupType == types.PerfSummaryTypeAverage {
			keys[c.GroupInfo.GetElementDescription().Key+"."+c.NameInfo.GetElementDescription().Key] = c.Key
		}
	}

	type vmEntry struct {
		vm  *topology.VM
		ref types.ManagedObjectReference
	}
	byRole := map[string][]vmEntry{}
	for _, cl := range e.sim.Clusters {
		for i, vm := range cl.Cluster.VMs {
			byRole[vm.Role] = append(byRole[vm.Role], vmEntry{vm: vm, ref: cl.VMs[i]})
		}
	}

	readLeaf := func(t *testing.T, ref types.ManagedObjectReference, path string) int32 {
		t.Helper()
		var out mo.VirtualMachine
		if err := pc.RetrieveOne(ctx, ref, []string{path}, &out); err != nil {
			t.Fatalf("retrieve %s: %v", path, err)
		}
		switch path {
		case "summary.quickStats.balloonedMemory":
			return out.Summary.QuickStats.BalloonedMemory
		case "summary.quickStats.swappedMemory":
			return out.Summary.QuickStats.SwappedMemory
		default:
			t.Fatalf("unexpected leaf path %s", path)
			return 0
		}
	}

	readPerf := func(t *testing.T, ref types.ManagedObjectReference, names ...string) map[string]int64 {
		t.Helper()
		var ids []types.PerfMetricId
		for _, name := range names {
			ids = append(ids, types.PerfMetricId{CounterId: keys[name]})
		}
		r, err := methods.QueryPerf(ctx, e.client, &types.QueryPerf{
			This:      pm,
			QuerySpec: []types.PerfQuerySpec{{Entity: ref, IntervalId: 20, MaxSample: 1, MetricId: ids}},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int64{}
		for _, m := range r.Returnval {
			for _, v := range m.(*types.PerfEntityMetric).Value {
				s := v.(*types.PerfMetricIntSeries)
				for _, name := range names {
					if keys[name] == s.Id.CounterId && len(s.Value) > 0 {
						out[name] = s.Value[len(s.Value)-1]
					}
				}
			}
		}
		return out
	}

	roles := append([]string{""}, scenario.Roles...)
	for _, role := range roles {
		label := role
		if label == "" {
			label = "rightSized"
		}
		t.Run(label, func(t *testing.T) {
			entries := byRole[role]
			if len(entries) == 0 {
				t.Fatalf("no VM with role %q", role)
			}
			for _, entry := range entries {
				var vmMo mo.VirtualMachine
				if err := pc.RetrieveOne(ctx, entry.ref, []string{"summary.quickStats", "runtime.maxCpuUsage"}, &vmMo); err != nil {
					t.Fatal(err)
				}
				q := vmMo.Summary.QuickStats
				cpuCap := vmMo.Runtime.MaxCpuUsage
				memCap := int32(entry.vm.MemoryMB)

				leafBalloon := readLeaf(t, entry.ref, "summary.quickStats.balloonedMemory")
				leafSwapped := readLeaf(t, entry.ref, "summary.quickStats.swappedMemory")
				if leafBalloon != q.BalloonedMemory || leafSwapped != q.SwappedMemory {
					t.Errorf("%s: leaf quickStats balloon=%d swapped=%d, struct balloon=%d swapped=%d",
						entry.vm.Name, leafBalloon, leafSwapped, q.BalloonedMemory, q.SwappedMemory)
				}

				switch role {
				case scenario.RolePoweredOff:
					if q.OverallCpuUsage != 0 || q.OverallCpuDemand != 0 || q.GuestMemoryUsage != 0 ||
						q.HostMemoryUsage != 0 || q.BalloonedMemory != 0 || q.SwappedMemory != 0 || q.UptimeSeconds != 0 {
						t.Errorf("%s poweredOff quickStats not zero: %+v", entry.vm.Name, q)
					}
				case scenario.RoleIdle:
					if q.OverallCpuUsage >= 100 || q.HostMemoryUsage > memCap/5 ||
						q.BalloonedMemory != 0 || q.SwappedMemory != 0 || q.UptimeSeconds <= 0 {
						t.Errorf("%s idle quickStats: %+v", entry.vm.Name, q)
					}
				case scenario.RoleOversized:
					if q.OverallCpuUsage*10 > cpuCap || q.HostMemoryUsage*4 > memCap ||
						q.BalloonedMemory != 0 || q.SwappedMemory != 0 || q.UptimeSeconds <= 0 {
						t.Errorf("%s oversized quickStats: %+v (cap %d MHz, %d MB)", entry.vm.Name, q, cpuCap, memCap)
					}
				case scenario.RoleUndersized:
					wantBalloon := memCap * 4 / 100
					wantSwapped := memCap * 2 / 100
					if q.OverallCpuDemand < cpuCap*9/10 || q.HostMemoryUsage*10 < memCap*9 ||
						q.BalloonedMemory != wantBalloon || q.SwappedMemory != wantSwapped || q.UptimeSeconds <= 0 {
						t.Errorf("%s undersized quickStats: %+v (want balloon=%d MB swapped=%d MB, cap %d MHz %d MB)",
							entry.vm.Name, q, wantBalloon, wantSwapped, cpuCap, memCap)
					}
					perfVals := readPerf(t, entry.ref, "mem.vmmemctl", "mem.swapped")
					if int64(q.BalloonedMemory)*1024 != perfVals["mem.vmmemctl"] {
						t.Errorf("%s: quickStats balloonedMemory=%d MB disagrees with mem.vmmemctl=%d KB",
							entry.vm.Name, q.BalloonedMemory, perfVals["mem.vmmemctl"])
					}
					if int64(q.SwappedMemory)*1024 != perfVals["mem.swapped"] {
						t.Errorf("%s: quickStats swappedMemory=%d MB disagrees with mem.swapped=%d KB",
							entry.vm.Name, q.SwappedMemory, perfVals["mem.swapped"])
					}
				case scenario.RoleOldSnapshot, "":
					if q.HostMemoryUsage*100 < memCap*60 || q.OverallCpuDemand*100 > cpuCap*95 ||
						q.BalloonedMemory != 0 || q.SwappedMemory != 0 || q.UptimeSeconds <= 0 {
						t.Errorf("%s %s quickStats: %+v (cap %d MHz, %d MB)", entry.vm.Name, label, q, cpuCap, memCap)
					}
				}
			}
		})
	}
}

// Cluster summary.usageSummary CPU and memory demand follow the live
// workload model of powered-on VMs (not their configured sizes), so a
// cluster full of oversized VMs reports low actual demand instead of 100%
// of their 32 GiB allocation.
func TestClusterUsageSummaryDemandFollowsLiveWorkload(t *testing.T) {
	sc := scenario.Phase1("cluster-demand-live")
	sc.Datacenters[0].Clusters = 2
	sc.Defaults.Hosts = 3
	sc.Defaults.VMs.PerHost = scenario.IntPtr(2)
	sc.Clusters = []scenario.ClusterOverride{
		{Key: "dc-01/cluster-01", ClusterSpec: scenario.ClusterSpec{VMs: scenario.VMSpec{Rightsizing: &scenario.Rightsizing{Oversized: 100}}}},
		{Key: "dc-01/cluster-02", ClusterSpec: scenario.ClusterSpec{VMs: scenario.VMSpec{Rightsizing: &scenario.Rightsizing{PoweredOff: 100}}}},
	}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	e := startTopology(t, topology.Generate(sc, registry.InMemory(sc.Seed)))
	ctx := context.Background()
	pc := property.DefaultCollector(e.client)

	// Read oversized cluster via summary, summary.usageSummary, and leaf paths.
	overRef := e.sim.Clusters[0].Ref
	var viaSummary mo.ClusterComputeResource
	if err := pc.RetrieveOne(ctx, overRef, []string{"summary"}, &viaSummary); err != nil {
		t.Fatal(err)
	}
	u1 := viaSummary.Summary.(*types.ClusterComputeResourceSummary).UsageSummary

	readProps := func(ref types.ManagedObjectReference, paths ...string) map[string]any {
		t.Helper()
		res, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{
			This: e.client.ServiceContent.PropertyCollector,
			SpecSet: []types.PropertyFilterSpec{{
				PropSet:   []types.PropertySpec{{Type: ref.Type, PathSet: paths}},
				ObjectSet: []types.ObjectSpec{{Obj: ref}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		for _, obj := range res.Returnval.Objects {
			for _, p := range obj.PropSet {
				out[p.Name] = p.Val
			}
		}
		return out
	}
	usageProps := readProps(overRef, "summary.usageSummary")
	u2 := usageProps["summary.usageSummary"].(types.ClusterUsageSummary)
	leafProps := readProps(overRef, "summary.usageSummary.cpuDemandMhz", "summary.usageSummary.memDemandMB")
	leafCPU := leafProps["summary.usageSummary.cpuDemandMhz"].(int32)
	leafMem := leafProps["summary.usageSummary.memDemandMB"].(int32)
	if u1.CpuDemandMhz != u2.CpuDemandMhz || u1.MemDemandMB != u2.MemDemandMB ||
		u1.CpuDemandMhz != leafCPU || u1.MemDemandMB != leafMem {
		t.Fatalf("usageSummary forms disagree: summary=%+v usage=%+v leaf=(%d,%d)", u1, u2, leafCPU, leafMem)
	}
	configuredMem := int32(len(e.sim.Clusters[0].Cluster.VMs) * topology.OversizedMemoryMB)
	if u1.MemDemandMB <= 0 || u1.MemDemandMB >= configuredMem/4 {
		t.Errorf("oversized cluster MemDemandMB = %d MB (configured %d MB); want live use well under 25%%", u1.MemDemandMB, configuredMem)
	}
	// Sum VM quickStats on the oversized cluster and confirm cluster demand matches.
	var sumCPU, sumMem int32
	for _, vmRef := range e.sim.Clusters[0].VMs {
		var vmMo mo.VirtualMachine
		if err := pc.RetrieveOne(ctx, vmRef, []string{"summary.quickStats"}, &vmMo); err != nil {
			t.Fatal(err)
		}
		sumCPU += vmMo.Summary.QuickStats.OverallCpuDemand
		sumMem += vmMo.Summary.QuickStats.HostMemoryUsage
	}
	if u1.CpuDemandMhz != sumCPU || u1.MemDemandMB != sumMem {
		t.Errorf("cluster usageSummary demand %d MHz / %d MB != sum of VM quickStats %d MHz / %d MB",
			u1.CpuDemandMhz, u1.MemDemandMB, sumCPU, sumMem)
	}

	// Powered-off cluster reports 0 / 0.
	var offCl mo.ClusterComputeResource
	if err := pc.RetrieveOne(ctx, e.sim.Clusters[1].Ref, []string{"summary"}, &offCl); err != nil {
		t.Fatal(err)
	}
	uOff := offCl.Summary.(*types.ClusterComputeResourceSummary).UsageSummary
	if uOff.CpuDemandMhz != 0 || uOff.MemDemandMB != 0 {
		t.Errorf("powered-off cluster demand = %d MHz / %d MB, want 0 / 0", uOff.CpuDemandMhz, uOff.MemDemandMB)
	}
}
