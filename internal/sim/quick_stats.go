package sim

import (
	"strings"
	"time"

	"github.com/vmware/govmomi/vim25/types"
)

func quickStatsProperty(prop types.DynamicProperty, n *workloadNode, w workload, now time.Time) types.DynamicProperty {
	uptime := int32(0)
	if n.active && !n.boot.IsZero() {
		uptime = int32(max(0, now.Sub(n.boot)/time.Second))
	}
	vm := func(q types.VirtualMachineQuickStats) types.VirtualMachineQuickStats {
		q.OverallCpuUsage = int32(w.cpu)
		q.OverallCpuDemand = int32(w.demand)
		q.GuestMemoryUsage = int32(w.activeMemory)
		q.HostMemoryUsage = int32(w.memory)
		q.BalloonedMemory = int32(w.balloon)
		q.SwappedMemory = int32(w.swapped)
		q.UptimeSeconds = uptime
		return q
	}
	host := func(q types.HostListSummaryQuickStats) types.HostListSummaryQuickStats {
		q.OverallCpuUsage = int32(w.cpu)
		q.OverallMemoryUsage = int32(w.memory)
		q.Uptime = uptime
		return q
	}
	cluster := func(u types.ClusterUsageSummary) types.ClusterUsageSummary {
		u.CpuDemandMhz = int32(w.demand)
		u.MemDemandMB = int32(w.memory)
		return u
	}
	switch v := prop.Val.(type) {
	case types.VirtualMachineSummary:
		v.QuickStats = vm(v.QuickStats)
		prop.Val = v
	case *types.VirtualMachineSummary:
		if v != nil {
			c := *v
			c.QuickStats = vm(c.QuickStats)
			prop.Val = &c
		}
	case types.HostListSummary:
		v.QuickStats = host(v.QuickStats)
		prop.Val = v
	case *types.HostListSummary:
		if v != nil {
			c := *v
			c.QuickStats = host(c.QuickStats)
			prop.Val = &c
		}
	case types.VirtualMachineQuickStats:
		prop.Val = vm(v)
	case *types.VirtualMachineQuickStats:
		if v != nil {
			c := vm(*v)
			prop.Val = &c
		}
	case types.HostListSummaryQuickStats:
		prop.Val = host(v)
	case *types.HostListSummaryQuickStats:
		if v != nil {
			c := host(*v)
			prop.Val = &c
		}
	case types.ClusterComputeResourceSummary:
		if v.UsageSummary != nil {
			u := cluster(*v.UsageSummary)
			v.UsageSummary = &u
		}
		prop.Val = v
	case *types.ClusterComputeResourceSummary:
		if v != nil {
			c := *v
			if c.UsageSummary != nil {
				u := cluster(*c.UsageSummary)
				c.UsageSummary = &u
			}
			prop.Val = &c
		}
	case types.ClusterUsageSummary:
		prop.Val = cluster(v)
	case *types.ClusterUsageSummary:
		if v != nil {
			u := cluster(*v)
			prop.Val = &u
		}
	default:
		if strings.HasPrefix(prop.Name, "summary.quickStats.") {
			switch strings.TrimPrefix(prop.Name, "summary.quickStats.") {
			case "overallCpuUsage":
				prop.Val = int32(w.cpu)
			case "overallCpuDemand":
				prop.Val = int32(w.demand)
			case "guestMemoryUsage":
				prop.Val = int32(w.activeMemory)
			case "hostMemoryUsage", "overallMemoryUsage":
				prop.Val = int32(w.memory)
			case "balloonedMemory":
				prop.Val = int32(w.balloon)
			case "swappedMemory":
				prop.Val = int32(w.swapped)
			case "uptime", "uptimeSeconds":
				prop.Val = uptime
			}
		} else if strings.HasPrefix(prop.Name, "summary.usageSummary.") {
			switch strings.TrimPrefix(prop.Name, "summary.usageSummary.") {
			case "cpuDemandMhz":
				prop.Val = int32(w.demand)
			case "memDemandMB":
				prop.Val = int32(w.memory)
			}
		}
	}
	return prop
}
