package control

import (
	"fmt"
	"log"
	"maps"
	"sort"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// vmResized keeps the sizes tools gave VMs (a rightsizing action from VCF
// Operations, say) in the scenario's vmSizes, so that a rebuild or a
// restart makes those VMs that size again. The running vCenter already has
// the change and is not rebuilt.
func (c *Controller) vmResized(from *sim.Simulator) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.applied()
	if c.stopping.Load() || cur == nil || from == nil || cur.sim != from {
		return // a vCenter that has since been replaced
	}
	c.keepVMSizes(cur)
}

// keepVMSizes records the current sizes while c.mu is held.
func (c *Controller) keepVMSizes(cur *running) {
	from := cur.sim
	sizes := from.VMSizes()
	next := clone(cur.sc)
	var told []string
	for _, cl := range cur.topo.Clusters() {
		want, had := sizes[cl.Key], next.VMSizes(cl.Key)
		// vcsim takes any size. One the scenario cannot hold (1000 vCPUs,
		// 2 MB) is not kept, and the VM's entry stays what it was: it must
		// not stop the sizes of the other VMs from being kept.
		for n, size := range want {
			if size.InRange() {
				continue
			}
			log.Printf("control: %s: %s is not a size a VM can have, and is not kept", vmName(cl, n), vmSizeText(size))
			if was, ok := had[n]; ok {
				want[n] = was
			} else {
				delete(want, n)
			}
		}
		if maps.Equal(want, had) {
			continue
		}
		override(next, cl.Key).VMSizes = want
		for n, size := range want {
			if had[n] != size {
				told = append(told, fmt.Sprintf("%s to %s", vmName(cl, n), vmSizeText(size)))
			}
		}
		for n := range had {
			if _, ok := want[n]; !ok {
				told = append(told, vmName(cl, n)+" back to the size it was built with")
			}
		}
	}
	if len(told) == 0 {
		return
	}
	if err := clone(next).Validate(); err != nil {
		// what the tool did cannot be kept; the running vCenter still has it
		log.Printf("control: VM sizes not saved: %v", err)
		return
	}
	c.cur.Store(&running{version: cur.version, at: cur.at, sc: next, topo: cur.topo, sim: cur.sim})
	sort.Strings(told)
	c.addHistory("A tool resized " + strings.Join(told, ", ") + ".")
	c.save()
}

// carryResizedVMSizes folds in tool resizes that finished after the console
// planned next. Explicit size changes in next take precedence.
func carryResizedVMSizes(next, before, after *scenario.Scenario) {
	for _, key := range next.ClusterKeys() {
		had, latest := before.VMSizes(key), after.VMSizes(key)
		if maps.Equal(had, latest) {
			continue
		}
		want := next.VMSizes(key)
		changed := false
		for n, size := range had {
			if _, resized := latest[n]; !resized && want[n] == size {
				delete(want, n)
				changed = true
			}
		}
		for n, size := range latest {
			if want[n] != had[n] || size == had[n] {
				continue
			}
			if want == nil {
				want = make(map[int]scenario.VMSize)
			}
			want[n] = size
			changed = true
		}
		if changed {
			if len(want) == 0 {
				want = nil
			}
			override(next, key).VMSizes = want
		}
	}
}

// dropUnusedVMSizes forgets the kept sizes a new vCenter did not build: those
// of VMs that have another role since a tool resized them (shares, pins, the
// console) or that are gone. r.sc is the new scenario's own copy.
func dropUnusedVMSizes(r *running) {
	built := r.sim.VMSizes()
	for i := range r.sc.Clusters {
		o := &r.sc.Clusters[i]
		for n := range o.VMSizes {
			if _, ok := built[o.Key][n]; !ok {
				delete(o.VMSizes, n)
			}
		}
		if len(o.VMSizes) == 0 {
			o.VMSizes = nil
		}
	}
}

// vmName is the name of a cluster's VM by number.
func vmName(cl *topology.Cluster, n int) string {
	for _, vm := range cl.LiveVMs() {
		if vm.Index+1 == n {
			return vm.Name
		}
	}
	return fmt.Sprintf("%s VM %d", cl.Name, n)
}

func vmSizeText(s scenario.VMSize) string {
	mem := fmt.Sprintf("%d MB", s.MemoryMB)
	if s.MemoryMB%1024 == 0 {
		mem = fmt.Sprintf("%d GB", s.MemoryMB/1024)
	}
	return fmt.Sprintf("%s and %s", plural(s.CPUs, "vCPU"), mem)
}
