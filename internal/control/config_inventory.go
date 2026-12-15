package control

import (
	"fmt"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// What a document removes is decided from the inventory the two
// configurations generate, object by object, not from the settings that
// changed: every datacenter, distributed switch, port group, cluster, host,
// VM and datastore (vSAN, NFS, iSCSI and local VMFS) a tool can see. Each
// one that is in the inventory served now and not in the new one is a
// removal. The confirmation lists them in words and is asked for once,
// before the document is applied or scheduled.

// Every object is keyed by the logical key the identity registry allocates
// its serial under (see topology.Generate), so two objects are the same
// exactly when they have the same ids. An iSCSI LUN belongs to the cluster
// its storage is for: a same-name LUN moved to another cluster is a new
// datastore.

// invObject is one thing a tool sees, with what it belongs to.
type invObject struct {
	kind    string // datacenter, vds, portgroup, cluster, host, vm, vsan, nfs, lun, local
	dc      string // datacenter key
	cluster string // cluster key, for what lives in a cluster
	host    string // host key, for a local datastore
	name    string
}

// inventoryOf is every object of a generated inventory by id.
func inventoryOf(t *topology.Topology) map[string]invObject {
	out := map[string]invObject{}
	for _, dc := range t.Datacenters {
		out["datacenter:"+dc.Key] = invObject{kind: "datacenter", dc: dc.Key, name: dc.Name}
		out["vds:"+dc.Key+"/"+dc.VDS] = invObject{kind: "vds", dc: dc.Key, name: dc.VDS}
		for _, pg := range topology.Portgroups {
			out["portgroup:"+dc.Key+"/"+pg] = invObject{kind: "portgroup", dc: dc.Key, name: pg}
		}
		for _, n := range dc.NFS {
			out["nfs:"+dc.Key+"/"+n.Spec.Name] = invObject{kind: "nfs", dc: dc.Key, name: n.Spec.Name}
		}
		for _, st := range dc.ISCSI {
			for _, l := range st.LUNs {
				out["lun:"+st.Spec.Cluster+"/"+l.Spec.Name] = invObject{kind: "lun", dc: dc.Key, name: l.Spec.Name}
			}
		}
		for _, cl := range dc.Clusters {
			out["cluster:"+cl.Key] = invObject{kind: "cluster", dc: dc.Key, cluster: cl.Key, name: cl.Name}
			out["vsan:"+cl.Key] = invObject{kind: "vsan", dc: dc.Key, cluster: cl.Key, name: cl.Datastore}
			for _, h := range cl.Hosts {
				out["host:"+h.Key] = invObject{kind: "host", dc: dc.Key, cluster: cl.Key, name: h.Name}
				for _, d := range h.Devices {
					if !d.Claimed {
						out["local:"+d.Key] = invObject{kind: "local", dc: dc.Key, cluster: cl.Key, host: h.Key, name: d.Key}
					}
				}
			}
			for _, vm := range cl.VMs {
				out["vm:"+vm.Key] = invObject{kind: "vm", dc: dc.Key, cluster: cl.Key, name: vm.Name}
			}
		}
	}
	return out
}

// removals is what goes when the inventory before becomes the one after:
// the ids, sorted, and sentences that between them account for every one.
func removals(old *scenario.Scenario, before, after *topology.Topology) ([]string, []Item) {
	a, b := inventoryOf(before), inventoryOf(after)
	gone := map[string]invObject{}
	for id, o := range a {
		if _, ok := b[id]; !ok {
			gone[id] = o
		}
	}
	ids := sortedKeys(gone)
	if len(ids) == 0 {
		return nil, nil
	}
	said := map[string]bool{}
	var out []Item
	count := func(match func(invObject) bool) (n int) {
		for _, id := range ids {
			if !said[id] && match(gone[id]) {
				said[id] = true
				n++
			}
		}
		return n
	}
	multi := len(old.Datacenters) > 1
	where := func(dc string) string {
		if multi {
			return " in " + dc
		}
		return ""
	}

	// a datacenter, with its switch, port groups and shared storage
	for _, dc := range before.Datacenters {
		if _, ok := gone["datacenter:"+dc.Key]; !ok {
			continue
		}
		said["datacenter:"+dc.Key] = true
		net := count(func(o invObject) bool { return o.dc == dc.Key && (o.kind == "vds" || o.kind == "portgroup") })
		stores := count(func(o invObject) bool { return o.dc == dc.Key && (o.kind == "nfs" || o.kind == "lun") })
		parts := []string{}
		if net > 0 {
			parts = append(parts, fmt.Sprintf("its distributed switch %s and %s", dc.VDS, plural(net-1, "port group")))
		}
		if stores > 0 {
			parts = append(parts, plural(stores, "shared datastore"))
		}
		with := ""
		if len(parts) > 0 {
			with = ", with " + listAnd(parts)
		}
		out = append(out, say("**The datacenter %s is removed**%s. A tool sees them as deleted.", dc.Name, with))
	}
	// a cluster, with everything in it
	for _, cl := range before.Clusters() {
		if _, ok := gone["cluster:"+cl.Key]; !ok {
			continue
		}
		said["cluster:"+cl.Key] = true
		hosts := count(func(o invObject) bool { return o.cluster == cl.Key && o.kind == "host" })
		vms := count(func(o invObject) bool { return o.cluster == cl.Key && o.kind == "vm" })
		vsan := count(func(o invObject) bool { return o.cluster == cl.Key && o.kind == "vsan" })
		locals := count(func(o invObject) bool { return o.cluster == cl.Key && o.kind == "local" })
		stores := []string{}
		if vsan > 0 {
			stores = append(stores, "its vSAN datastore")
		}
		if locals > 0 {
			stores = append(stores, plural(locals, "local datastore"))
		}
		along := ""
		if len(stores) > 0 {
			along = ", along with " + listAnd(stores)
		}
		out = append(out, say("**%s is removed:** its %s and %s disappear%s. A tool sees them as deleted.",
			clusterLabel(old, cl.Key), plural(hosts, "host"), plural(vms, "VM"), along))
	}
	// what a cluster that stays loses
	for _, cl := range before.Clusters() {
		name := clusterLabel(old, cl.Key)
		var hosts []string
		for _, h := range cl.Hosts {
			if _, ok := gone["host:"+h.Key]; ok && !said["host:"+h.Key] {
				said["host:"+h.Key] = true
				hosts = append(hosts, h.Name)
			}
		}
		if len(hosts) > 0 {
			left := len(cl.Hosts) - len(hosts)
			if h := clusterIn(after, cl.Key); h != nil {
				left = len(h.Hosts)
			}
			locals := count(func(o invObject) bool {
				return o.kind == "local" && o.cluster == cl.Key && gone["host:"+o.host].kind == "host"
			})
			also := ""
			if locals > 0 {
				also = fmt.Sprintf(", with %s", plural(locals, "local datastore"))
			}
			out = append(out, say("**%s loses %s**%s: %s%s. A tool sees them as deleted.", name, plural(len(hosts), "host"), fromTo(len(cl.Hosts), left), listAnd(shortNames(hosts)), also))
		}
		if n := count(func(o invObject) bool { return o.kind == "vm" && o.cluster == cl.Key }); n > 0 {
			left := len(cl.VMs) - n
			if c := clusterIn(after, cl.Key); c != nil {
				left = len(c.VMs)
			}
			out = append(out, say("**%s loses %s**%s. A tool sees them as deleted.", name, plural(n, "VM"), fromTo(len(cl.VMs), left)))
		}
		if n := count(func(o invObject) bool { return o.kind == "local" && o.cluster == cl.Key }); n > 0 {
			out = append(out, say("**%s loses %s**, one per local disk given up on its hosts. A tool sees them as deleted.", name, plural(n, "local VMFS datastore")))
		}
		if count(func(o invObject) bool { return o.kind == "vsan" && o.cluster == cl.Key }) > 0 {
			out = append(out, say("**The vSAN datastore of %s is removed.** A tool sees it as deleted.", name))
		}
	}
	// shared datastores
	for _, id := range ids {
		o := gone[id]
		if said[id] || (o.kind != "nfs" && o.kind != "lun") {
			continue
		}
		said[id] = true
		out = append(out, say("**The datastore %s%s is removed.** A tool sees it as deleted.", o.name, where(o.dc)))
	}
	// anything else, so nothing goes unsaid
	var rest []string
	for _, id := range ids {
		if !said[id] {
			rest = append(rest, gone[id].kind+" "+gone[id].name)
		}
	}
	if len(rest) > 0 {
		out = append(out, say("**Also removed:** %s. A tool sees them as deleted.", strings.Join(rest, ", ")))
	}
	return ids, out
}

func clusterIn(t *topology.Topology, key string) *topology.Cluster {
	for _, cl := range t.Clusters() {
		if cl.Key == key {
			return cl
		}
	}
	return nil
}

// fromTo is " (4 to 3)", or nothing when the count stays the same because
// as many come as go.
func fromTo(a, b int) string {
	if a == b {
		return ""
	}
	return fmt.Sprintf(" (%d to %d)", a, b)
}
