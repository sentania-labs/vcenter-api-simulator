package control

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const mib int64 = 1 << 20

// The memory a vCenter of a given size needs, from measurements of the real
// binary (issue 116: vSAN ESA clusters of 4 hosts, the default VM shape, RSS
// as the operating system reports it, in decimal units):
//
//	idle RSS  = 48 MB + 175 kB a host + 30 kB a VM
//	change    = 48 MB + 2.2 * (175 kB a host + 30 kB a VM)
//
// A change builds a whole second vCenter beside the running one, so the part
// that grows with the inventory exists twice, plus the build's own garbage:
// 2.2 times. The fixed 48 MB (the Go runtime, the catalog) is not copied.
// Checked against the measured peaks (estimate / measured):
//
//	  40 hosts,     40 VMs:   48 + 2.2 * (  7.0 +    1.2) =   66 /   82 MB  -19%
//	 200 hosts,    200 VMs:   48 + 2.2 * ( 35.0 +    6.0) =  138 /  156 MB  -11%
//	 400 hosts,    400 VMs:   48 + 2.2 * ( 70.0 +   12.0) =  228 /  257 MB  -11%
//	1200 hosts,  1,200 VMs:   48 + 2.2 * (210.0 +   36.0) =  589 /  596 MB   -1%
//	 100 hosts,  5,000 VMs:   48 + 2.2 * ( 17.5 +  150.0) =  417 /  455 MB   -8%
//	 200 hosts, 20,000 VMs:   48 + 2.2 * ( 35.0 +  600.0) = 1445 / 1356 MB   +7%
//	 400 hosts, 60,000 VMs:   48 + 2.2 * ( 70.0 + 1800.0) = 4162 / 4104 MB   +1%
//
// TestMemoryEstimateMatchesMeasurements keeps it within 30% of each.
//
// Tools that collect need memory on top, and it grows with the inventory:
// two clients reading every property of every object with full request
// capture (docs/sizing.md) added 98 MiB at 800 VMs and 547 MiB at 5,009 VMs,
// about 112 KiB a VM. The allowance for two collectors is 32 MiB plus that.
const (
	baseBytes        = 48_000_000
	hostBytes        = 175_000
	vmBytes          = 30_000
	changeTenths     = 22 // the change factor, 2.2, in tenths
	collectorBase    = 32 * mib
	collectorVMBytes = 112 << 10
)

// changePeak is the memory a change to a vCenter of this size peaks at,
// before any tool collects.
func changePeak(p *Projection) int64 {
	grows := int64(p.Hosts)*hostBytes + int64(p.VMs)*vmBytes
	return baseBytes + grows*changeTenths/10
}

// MemoryRequired is the memory to allow for a vCenter of this size: a change
// in progress while two tools collect everything, rounded up to 64 MiB. It is
// a planning figure from measurements, not a promise: see docs/sizing.md.
func MemoryRequired(p *Projection) int64 {
	n := changePeak(p) + collectorBase + int64(p.VMs)*collectorVMBytes
	return (n + 64*mib - 1) / (64 * mib) * 64 * mib
}

// memoryLimit walks this process's cgroup v2 ancestry because a parent slice
// may enforce a tighter limit than its leaf. Missing/unlimited is unknown.
func memoryLimit() int64 {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return limitUnder("/sys/fs/cgroup", path)
		}
	}
	return 0
}
func limitUnder(root, path string) int64 {
	dir := filepath.Join(root, filepath.Clean("/"+path))
	var limit int64
	for {
		b, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err == nil {
			n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
			if err == nil && n > 0 && (limit == 0 || n < limit) {
				limit = n
			}
		}
		if dir == root {
			return limit
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent, root) {
			return limit
		}
		dir = parent
	}
}
func memoryLine(p *Projection, limit int64) Item {
	need := MemoryRequired(p)
	text := fmt.Sprintf("Allow about %d MiB of memory for %s and %s, including two collectors and rebuilding.", need/mib, plural(p.Hosts, "host"), plural(p.VMs, "VM"))
	if limit > 0 && need > limit {
		text += fmt.Sprintf(" This size will not fit the process memory limit of %d MiB. Raise the container memory limit to at least %d MiB before applying it.", limit/mib, need/mib)
	} else if limit > 0 {
		text += fmt.Sprintf(" The process memory limit is %d MiB.", limit/mib)
	}
	return note("%s", text)
}
