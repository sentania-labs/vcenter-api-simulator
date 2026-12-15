package scenario

import (
	"fmt"
	"strconv"
)

// MaxObjects is the most inventory a scenario may ask for, counting every
// cluster, host, VM and the parts each is built with (host CPU threads,
// DOM worlds, devices, uplinks, virtual disks). The largest shipped example
// (scale-100: 848 hosts, 3,392 VMs) is about 95,000; this leaves ten times
// that and more, and stops a short document from asking for billions.
const MaxObjects = 1_000_000

// bounded adds and multiplies counts, saturating just above MaxObjects so
// no sum or product can overflow.
type bounded int64

const over = bounded(MaxObjects + 1)

func nonneg(n int) bounded {
	if n < 0 {
		return 0
	}
	if int64(n) > int64(over) {
		return over
	}
	return bounded(n)
}

func (a bounded) plus(b bounded) bounded {
	if a+b > over {
		return over
	}
	return a + b
}

func (a bounded) times(b bounded) bounded {
	if a == 0 || b == 0 {
		return 0
	}
	if a > over/b {
		return over
	}
	return min(a*b, over)
}

func maxOf(base int, list ...int) int {
	for _, v := range list {
		base = max(base, v)
	}
	return base
}

// CheckSize says whether the scenario stays within MaxObjects. It works
// on the values as written, before anything is generated, taking the
// largest each draw could give, and never allocates in proportion to what
// is asked for. Validate calls it first.
func (s *Scenario) CheckSize() error {
	base := merge(builtin, s.Defaults)
	v := s.Vary
	perCluster := func(spec ClusterSpec, removedHosts, addedVMs int) bounded {
		hosts := nonneg(maxOf(spec.Hosts, v.Hosts...))
		perHost := nonneg(Int(spec.VMs.PerHost))
		domWorlds := nonneg(Int(spec.Host.DomWorlds))
		claimedDevices := nonneg(maxOf(spec.Host.ClaimedDevices, v.ClaimedDevices...))
		if v.VMsPerHost != nil {
			perHost = max(perHost, nonneg(v.VMsPerHost.Max))
		}
		if v.DomWorlds != nil {
			domWorlds = max(domWorlds, nonneg(v.DomWorlds.Max))
		}
		if spec.Architecture == ArchitectureNone {
			domWorlds, claimedDevices = 0, 0
		}
		parts := bounded(1).
			plus(nonneg(maxOf(spec.Host.Threads, v.Threads...))).
			plus(domWorlds).
			plus(claimedDevices).
			plus(nonneg(Int(spec.Host.LocalDevices))).
			plus(nonneg(spec.Host.VsanPnics))
		hosts = hosts.plus(nonneg(removedHosts))
		vms := hosts.times(perHost).plus(nonneg(addedVMs))
		return bounded(1).plus(hosts.times(parts)).plus(vms.times(bounded(1).plus(nonneg(spec.VMs.DisksPerVM))))
	}
	clusters := bounded(0)
	for _, dc := range s.Datacenters {
		clusters = clusters.plus(nonneg(dc.Clusters))
	}
	plain := clusters
	total := bounded(0)
	for _, c := range s.Clusters {
		total = total.plus(perCluster(merge(base, c.ClusterSpec), len(c.RemovedHosts), len(c.AddedVMs)))
		if plain > 0 {
			plain--
		}
	}
	total = total.plus(plain.times(perCluster(base, 0, 0)))
	if total > MaxObjects {
		about := "more than " + group(MaxObjects)
		if total < over {
			about = "about " + group(int(total))
		}
		return fmt.Errorf("scenario: this configuration would build %s objects (clusters, hosts, VMs and the CPU threads, DOM worlds, devices and disks of each), and the simulator builds at most %s. Lower clusters, hosts, vms.perHost, host.threads or host.domWorlds", about, group(MaxObjects))
	}
	return nil
}

// group writes a count with thousands separators.
func group(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
