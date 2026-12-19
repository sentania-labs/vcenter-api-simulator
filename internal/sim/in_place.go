package sim

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/simulator/esx"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// An edit made in place changes the running vCenter the way a real vCenter
// changes: clusters come and go while tools stay signed in, and a tool that
// waits for updates is told. What it makes, it makes with the builder's own
// steps, in the builder's order and inside the reference ranges the
// identity registry reserves, so that the vCenter it leaves reads the same
// as one built from the edited scenario, references and all.

// Edit is a change made to the running vCenter in place.
type Edit struct {
	// Topology is the edited scenario's, generated against Registry.
	Topology *topology.Topology
	// Registry is the identity registry after the edit: a clone of the
	// running vCenter's, which the vCenter uses from now on.
	Registry *registry.Registry
	// Add and Remove are the keys of the clusters that come and go.
	Add, Remove []string
	// Hosts are the keys of the clusters whose hosts come or go.
	Hosts []string
}

// ErrNotInPlace is an edit Apply refuses before it changes anything: the
// caller makes it by a rebuild.
var ErrNotInPlace = errors.New("sim: the edit cannot be made in place")

// CheckEdit reports, changing nothing, whether Apply would refuse e with
// ErrNotInPlace.
func (s *Simulator) CheckEdit(e Edit) error {
	s.gate.RLock()
	defer s.gate.RUnlock()
	_, err := s.checkEdit(e)
	return err
}

// Apply makes an edit in place. Requests wait while it runs (Activity is
// the caller's to hold still); waits for updates go on and see the change.
// ErrNotInPlace changed nothing. Any other error leaves a vCenter that is
// partly changed: the caller replaces it.
func (s *Simulator) Apply(e Edit) error {
	s.gate.Lock()
	defer s.gate.Unlock()
	select {
	case <-s.closed:
		return errors.New("sim: the simulator is closed")
	default:
	}
	ctx := s.model.Service.Context
	reshaped, err := s.checkEdit(e)
	if err != nil {
		return err
	}
	// what Activity has done, read before anything changes, is put back on
	// the clusters whose hosts change, as a rebuild puts it back
	var live Live
	if s.life != nil {
		live = s.life.Snapshot()
	}
	high, err := liveCounter(ctx)
	if err != nil {
		return err
	}
	e.Registry.RaiseMorefHigh(high)
	s.registry = e.Registry
	known := map[types.ManagedObjectReference]bool{}
	for _, o := range ctx.Map.AllReference("Task") {
		known[o.Reference()] = true
	}
	s.tasks = newTaskWaiter(ctx)
	defer func() {
		ctx.Map.RemoveHandler(s.tasks)
		s.tasks = nil
	}()

	// what there is before the edit, and the datacenters it touches
	before := map[types.ManagedObjectReference]bool{}
	for _, o := range ctx.Map.AllReference("") {
		before[o.Reference()] = true
	}
	dcs := map[*topology.Datacenter]bool{}
	for _, key := range append(append([]string(nil), e.Remove...), e.Hosts...) {
		if refs := s.Cluster(key); refs != nil {
			dcs[refs.Cluster.Datacenter] = true
		}
	}
	for _, cl := range e.Topology.Clusters() {
		if slices.Contains(e.Add, cl.Key) {
			for _, dc := range s.Topology.Datacenters {
				if dc.Name == cl.Datacenter.Name {
					dcs[dc] = true
				}
			}
		}
	}

	gone := map[types.ManagedObjectReference]bool{}
	for _, key := range e.Remove {
		if err := s.removeCluster(ctx, key, gone); err != nil {
			return err
		}
	}
	var steps []step
	var edited []*ClusterRefs
	made := map[*topology.VM]bool{}
	for _, next := range reshaped {
		refs, more := s.takeHosts(ctx, next, made, gone)
		edited = append(edited, refs)
		steps = append(steps, more...)
	}
	added, err := s.splice(e.Topology, e.Add)
	if err != nil {
		return err
	}
	for _, refs := range added {
		steps = append(steps, s.clusterSteps(ctx, refs, false)...)
	}
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].order < steps[j].order })
	// vcsim writes a new VM's files under the datastore's address, which
	// for a finished cluster is the one a client reads: the backing
	// directory stands in while they are made, as for Activity's VMs
	for _, refs := range edited {
		// and vSAN is off in vcsim's eyes, as while the cluster was
		// built, or vcsim makes a datastore of its own for each new host;
		// finishCluster turns it on again
		if ccr, ok := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource); ok {
			ctx.WithLock(ccr, func() {
				ccr.ConfigurationEx.(*types.ClusterConfigInfoEx).VsanConfigInfo.Enabled = types.NewBool(false)
			})
		}
		if ds, ok := ctx.Map.Get(refs.Datastore).(*simulator.Datastore); ok {
			var address string
			ctx.WithLock(ds, func() { address, ds.Summary.Url = ds.Summary.Url, ds.Info.GetDatastoreInfo().Url })
			defer ctx.WithLock(ds, func() { ds.Summary.Url = address })
		}
	}
	for _, st := range hostsFirst(steps) {
		if err := s.runReserved(ctx, st.serial, st.run); err != nil {
			return err
		}
	}
	if err := s.finishClusters(ctx, added, nil); err != nil {
		return err
	}
	if err := s.finishClusters(ctx, edited, func(vm *topology.VM) bool { return made[vm] }); err != nil {
		return err
	}
	for _, refs := range edited {
		s.settleHosts(ctx, refs, made)
	}
	if cur, err := counter(ctx); err != nil {
		return err
	} else if high := s.registry.MorefHigh(); high > cur {
		if err := setCounter(ctx, high); err != nil {
			return err
		}
	}
	s.learnVMRefSpan(added)
	s.learnVMRefSpan(edited)
	s.forgetEditTasks(ctx, known, gone)
	s.clearAlarmStates(ctx, gone)
	s.reshapeSwitches(ctx)
	s.emptyDatacenterNetworks(ctx)
	if s.life != nil {
		s.life.clustersChanged(added, e.Remove)
		s.life.hostsChanged(edited, live)
		s.life.powerChanged(edited)
	}
	s.orderVMFolders(ctx, dcs)
	s.announceEdit(ctx, dcs, edited, before)
	// the views tools hold, now that the inventory is whole
	simulator.ReconcileViews(ctx)
	return nil
}

// checkEdit refuses, before anything changes, an edit whose clusters are
// not as it says, and returns the new generation of each cluster whose
// hosts change: one that is the same cluster, whose hosts and VMs that stay
// are the same hosts and VMs.
func (s *Simulator) checkEdit(e Edit) ([]*topology.Cluster, error) {
	if op := s.unkeptToolWrite(); op != "" {
		return nil, fmt.Errorf("%w: a tool's %s changed what a rebuild does not keep", ErrNotInPlace, op)
	}
	next := map[string]*topology.Cluster{}
	for _, cl := range e.Topology.Clusters() {
		next[cl.Key] = cl
	}
	if len(e.Topology.Datacenters) != len(s.Topology.Datacenters) {
		return nil, ErrNotInPlace
	}
	for i, dc := range e.Topology.Datacenters {
		if dc.Name != s.Topology.Datacenters[i].Name {
			return nil, ErrNotInPlace
		}
	}
	for _, key := range e.Remove {
		if s.Cluster(key) == nil || next[key] != nil {
			return nil, ErrNotInPlace
		}
	}
	for _, key := range e.Add {
		if s.Cluster(key) != nil || next[key] == nil {
			return nil, ErrNotInPlace
		}
	}
	var out []*topology.Cluster
	for _, key := range e.Hosts {
		refs, cl := s.Cluster(key), next[key]
		if refs == nil || cl == nil || !topology.SameCluster(refs.Cluster, cl) {
			return nil, fmt.Errorf("%w: cluster %s is not the same cluster", ErrNotInPlace, key)
		}
		hosts := map[string]*topology.Host{}
		for _, h := range refs.Cluster.Hosts {
			hosts[h.Key] = h
		}
		for _, h := range cl.Hosts {
			if was := hosts[h.Key]; was != nil && !topology.SameHost(was, h) {
				return nil, fmt.Errorf("%w: host %s is not the same host", ErrNotInPlace, h.Key)
			}
		}
		vms := map[string]*topology.VM{}
		for _, vm := range refs.Cluster.LiveVMs() {
			vms[vm.Key] = vm
		}
		running := s.runningVMs(refs)
		for _, vm := range cl.VMs {
			was := vms[vm.Key]
			if was == nil {
				continue
			}
			if !topology.SameVM(was, vm) {
				return nil, fmt.Errorf("%w: VM %s is not the same VM", ErrNotInPlace, vm.Key)
			}
			// the size the running VM has is the one it is to have
			if !s.hasSize(running[vm.Key], vm) {
				return nil, fmt.Errorf("%w: VM %s does not have the size the scenario gives it", ErrNotInPlace, vm.Key)
			}
		}
		out = append(out, cl)
	}
	return out, nil
}

// splice puts the edited topology's clusters in the running one: the ones
// it keeps stay the objects they are, with what Activity did to them, the
// added ones join their datacenter, and the removed ones leave it. It
// returns the added clusters' references, to be built.
func (s *Simulator) splice(topo *topology.Topology, add []string) ([]*ClusterRefs, error) {
	if len(topo.Datacenters) != len(s.Topology.Datacenters) {
		return nil, fmt.Errorf("sim: an edit in place keeps the datacenters")
	}
	adding := map[string]bool{}
	for _, k := range add {
		adding[k] = true
	}
	refsOf := map[string]*ClusterRefs{}
	for _, refs := range s.Clusters {
		refsOf[refs.Cluster.Key] = refs
	}
	var added []*ClusterRefs
	for i, next := range topo.Datacenters {
		dc := s.Topology.Datacenters[i]
		if dc.Name != next.Name {
			return nil, fmt.Errorf("sim: an edit in place keeps the datacenters")
		}
		var clusters []*topology.Cluster
		for _, cl := range next.Clusters {
			if refs := refsOf[cl.Key]; refs != nil && !adding[cl.Key] {
				clusters = append(clusters, refs.Cluster)
				continue
			}
			if !adding[cl.Key] {
				return nil, fmt.Errorf("sim: cluster %s is neither running nor added", cl.Key)
			}
			cl.Datacenter = dc
			refs := &ClusterRefs{Cluster: cl}
			refsOf[cl.Key] = refs
			added = append(added, refs)
			clusters = append(clusters, cl)
		}
		dc.Clusters = clusters
	}
	var list []*ClusterRefs
	for _, cl := range s.Topology.Clusters() {
		list = append(list, refsOf[cl.Key])
	}
	s.Clusters = list
	return added, nil
}

// removeCluster takes a cluster out of the running vCenter with everything
// that is its own: its VMs and their snapshots, its hosts and their
// managers, its datastores, its resource pools. What other objects say of
// them (the vDS's members, a folder's children) goes with them. gone
// collects what was removed.
func (s *Simulator) removeCluster(ctx *simulator.Context, key string, gone map[types.ManagedObjectReference]bool) error {
	refs := s.Cluster(key)
	if refs == nil {
		return fmt.Errorf("sim: no cluster %s", key)
	}
	ccr, ok := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	if !ok {
		return fmt.Errorf("sim: cluster %s is not in the inventory", key)
	}
	dc := s.dcs[refs.Cluster.Datacenter]
	var pools []types.ManagedObjectReference
	if ccr.ResourcePool != nil {
		pools = s.poolTree(ctx, *ccr.ResourcePool)
	}
	vms := map[types.ManagedObjectReference]bool{}
	for _, p := range pools {
		if pool, ok := ctx.Map.Get(p).(*simulator.ResourcePool); ok {
			ctx.WithLock(pool, func() {
				for _, vm := range pool.Vm {
					vms[vm] = true
				}
			})
		}
	}
	var hosts []types.ManagedObjectReference
	ctx.WithLock(ccr, func() { hosts = append(hosts, ccr.Host...) })
	for _, h := range hosts {
		if hs, ok := ctx.Map.Get(h).(*simulator.HostSystem); ok {
			ctx.WithLock(hs, func() {
				for _, vm := range hs.Vm {
					vms[vm] = true
				}
			})
		}
	}
	for _, vm := range sortedRefs(vms) {
		s.removeVM(ctx, vm, gone)
	}
	for _, h := range hosts {
		s.removeHost(ctx, dc, h, gone)
	}
	var stores []types.ManagedObjectReference
	ctx.WithLock(ccr, func() { stores = append(stores, ccr.Datastore...) })
	for _, ref := range stores {
		ds, ok := ctx.Map.Get(ref).(*simulator.Datastore)
		if !ok {
			continue
		}
		var mounted bool
		ctx.WithLock(ds, func() { mounted = len(ds.Host) > 0 })
		if !mounted {
			s.removeDatastore(ctx, dc, ds, gone)
		}
	}
	for i := len(pools) - 1; i >= 0; i-- {
		ctx.Map.Remove(ctx, pools[i])
		gone[pools[i]] = true
	}
	if ccr.EnvironmentBrowser != nil {
		ctx.Map.Remove(ctx, *ccr.EnvironmentBrowser)
		gone[*ccr.EnvironmentBrowser] = true
	}
	ctx.Map.RemoveReference(ctx, dc.hostFolder, &dc.hostFolder.ChildEntity, ccr.Self)
	ctx.Map.Remove(ctx, ccr.Self)
	gone[ccr.Self] = true

	s.Env.Unregister(refs.Ref, refs.Hosts)
	for _, h := range refs.Cluster.Hosts {
		delete(s.hosts, h)
	}
	return nil
}

// poolTree is a resource pool and every pool under it, parents first.
func (s *Simulator) poolTree(ctx *simulator.Context, root types.ManagedObjectReference) []types.ManagedObjectReference {
	out := []types.ManagedObjectReference{root}
	for i := 0; i < len(out); i++ {
		if pool, ok := ctx.Map.Get(out[i]).(*simulator.ResourcePool); ok {
			ctx.WithLock(pool, func() { out = append(out, pool.ResourcePool.ResourcePool...) })
		}
	}
	return out
}

func sortedRefs(set map[types.ManagedObjectReference]bool) []types.ManagedObjectReference {
	out := make([]types.ManagedObjectReference, 0, len(set))
	for ref := range set {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := refNumber(out[i]), refNumber(out[j]); a != b {
			return a < b
		}
		return out[i].Value < out[j].Value
	})
	return out
}

// removeVM takes a VM out of its folder, pool, host, networks and
// datastores, and removes it and its snapshots.
func (s *Simulator) removeVM(ctx *simulator.Context, ref types.ManagedObjectReference, gone map[types.ManagedObjectReference]bool) {
	obj, ok := ctx.Map.Get(ref).(*simulator.VirtualMachine)
	if !ok {
		return
	}
	var parent, pool, host *types.ManagedObjectReference
	var networks, stores, snapshots []types.ManagedObjectReference
	var home string
	ctx.WithLock(obj, func() {
		parent, pool, host = obj.Parent, obj.ResourcePool, obj.Runtime.Host
		if obj.Config != nil {
			home = obj.Config.Files.LogDirectory
		}
		networks = append(networks, obj.Network...)
		stores = append(stores, obj.Datastore...)
		if obj.Snapshot != nil {
			var walk func([]types.VirtualMachineSnapshotTree)
			walk = func(tree []types.VirtualMachineSnapshotTree) {
				for _, n := range tree {
					snapshots = append(snapshots, n.Snapshot)
					walk(n.ChildSnapshotList)
				}
			}
			walk(obj.Snapshot.RootSnapshotList)
		}
	})
	drop := func(ref *types.ManagedObjectReference, field func(mo.Reference) *[]types.ManagedObjectReference) {
		if ref == nil {
			return
		}
		if o := ctx.Map.Get(*ref); o != nil {
			if list := field(o); list != nil {
				ctx.Map.RemoveReference(ctx, o, list, obj.Self)
			}
		}
	}
	drop(parent, func(o mo.Reference) *[]types.ManagedObjectReference {
		if f, ok := o.(*simulator.Folder); ok {
			return &f.ChildEntity
		}
		return nil
	})
	drop(pool, func(o mo.Reference) *[]types.ManagedObjectReference {
		if p, ok := o.(*simulator.ResourcePool); ok {
			return &p.Vm
		}
		return nil
	})
	drop(host, func(o mo.Reference) *[]types.ManagedObjectReference {
		if h, ok := o.(*simulator.HostSystem); ok {
			return &h.Vm
		}
		return nil
	})
	for i := range networks {
		drop(&networks[i], func(o mo.Reference) *[]types.ManagedObjectReference {
			switch n := o.(type) {
			case *simulator.DistributedVirtualPortgroup:
				return &n.Vm
			case *mo.Network:
				return &n.Vm
			}
			return nil
		})
	}
	for i := range stores {
		drop(&stores[i], func(o mo.Reference) *[]types.ManagedObjectReference {
			if d, ok := o.(*simulator.Datastore); ok {
				return &d.Vm
			}
			return nil
		})
	}
	for _, snap := range snapshots {
		ctx.Map.Remove(ctx, snap)
		gone[snap] = true
	}
	// its files go with it, as a rebuild never made them: a VM made again
	// with the same number writes them afresh
	s.removeVMFiles(ctx, home, stores)
	ctx.Map.Remove(ctx, obj.Self)
	gone[obj.Self] = true
}

// removeVMFiles removes a VM's home directory ("[datastore] namespace/"),
// found on the datastores it uses, if it lies inside this simulator's own
// directory and is not a datastore's root.
func (s *Simulator) removeVMFiles(ctx *simulator.Context, home string, stores []types.ManagedObjectReference) {
	var p object.DatastorePath
	if s.home == "" || !p.FromString(home) {
		return
	}
	rel := filepath.Clean("/" + p.Path)
	if rel == "/" {
		return
	}
	for _, ref := range stores {
		ds, ok := ctx.Map.Get(ref).(*simulator.Datastore)
		if !ok {
			continue
		}
		var name, root string
		ctx.WithLock(ds, func() { name, root = ds.Name, ds.Info.GetDatastoreInfo().Url })
		if name != p.Datastore || root == "" {
			continue
		}
		dir := filepath.Join(root, rel)
		if in, err := filepath.Rel(s.home, dir); err == nil && in != "." && !strings.HasPrefix(in, "..") {
			_ = os.RemoveAll(dir)
		}
		return
	}
}

// removeHost takes a host out of the vDS and of the datastores it mounts,
// and removes it, its managers and its datastore browser.
func (s *Simulator) removeHost(ctx *simulator.Context, dc *dcRefs, ref types.ManagedObjectReference, gone map[types.ManagedObjectReference]bool) {
	hs, ok := ctx.Map.Get(ref).(*simulator.HostSystem)
	if !ok {
		return
	}
	if dc != nil && dc.dvs != nil {
		dvs := dc.dvs
		var pgs []types.ManagedObjectReference
		ctx.WithLock(dvs, func() {
			pgs = append(pgs, dvs.Portgroup...)
			ctx.Map.Update(ctx, dvs, []types.PropertyChange{{Name: "summary.hostMember", Val: without(dvs.Summary.HostMember, ref)}})
		})
		for _, p := range pgs {
			if pg, ok := ctx.Map.Get(p).(*simulator.DistributedVirtualPortgroup); ok {
				ctx.WithLock(pg, func() {
					ctx.Map.Update(ctx, pg, []types.PropertyChange{{Name: "host", Val: without(pg.Host, ref)}})
				})
			}
		}
	}
	var stores, owned []types.ManagedObjectReference
	var parent *types.ManagedObjectReference
	ctx.WithLock(hs, func() {
		stores = append(stores, hs.Datastore...)
		parent = hs.Parent
		managers := reflect.ValueOf(&hs.ConfigManager).Elem()
		for i := 0; i < managers.NumField(); i++ {
			if m, ok := managers.Field(i).Interface().(*types.ManagedObjectReference); ok && m != nil {
				owned = append(owned, *m)
			}
		}
		if hs.DatastoreBrowser.Value != "" {
			owned = append(owned, hs.DatastoreBrowser)
		}
	})
	for _, d := range stores {
		ds, ok := ctx.Map.Get(d).(*simulator.Datastore)
		if !ok {
			continue
		}
		ctx.WithLock(ds, func() {
			var mounts []types.DatastoreHostMount
			for _, m := range ds.Host {
				if m.Key != ref {
					mounts = append(mounts, m)
				}
			}
			ctx.Map.Update(ctx, ds, []types.PropertyChange{{Name: "host", Val: mounts}})
		})
	}
	if parent != nil {
		if cr, ok := ctx.Map.Get(*parent).(*simulator.ClusterComputeResource); ok {
			ctx.Map.RemoveReference(ctx, cr, &cr.Host, ref)
		}
	}
	seen := map[types.ManagedObjectReference]bool{}
	for _, m := range owned {
		if !seen[m] && ctx.Map.Get(m) != nil {
			seen[m] = true
			ctx.Map.Remove(ctx, m)
			gone[m] = true
		}
	}
	ctx.Map.Remove(ctx, ref)
	gone[ref] = true
}

// removeDatastore removes a datastore no host mounts any longer, its
// browser and its backing directory.
func (s *Simulator) removeDatastore(ctx *simulator.Context, dc *dcRefs, ds *simulator.Datastore, gone map[types.ManagedObjectReference]bool) {
	ctx.Map.RemoveReference(ctx, dc.dsFolder, &dc.dsFolder.ChildEntity, ds.Self)
	ctx.Map.RemoveReference(ctx, dc.dc, &dc.dc.Datastore, ds.Self)
	var dir string
	var browser types.ManagedObjectReference
	ctx.WithLock(ds, func() {
		dir = ds.Info.GetDatastoreInfo().Url
		browser = ds.Browser
	})
	ctx.Map.Remove(ctx, ds.Self)
	gone[ds.Self] = true
	if browser.Value != "" {
		ctx.Map.Remove(ctx, browser)
		gone[browser] = true
	}
	// only a directory this vCenter made for itself
	if rel, err := filepath.Rel(s.home, dir); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		_ = os.RemoveAll(dir)
	}
}

// forgetEditTasks removes what the edit's own creation calls left, as the
// builder does (forgetBuildTasks): every Task object that was not there
// before the edit and the references to it. Tasks that name a removed
// object, as theirs or as their result, go too: nothing they name is there
// to read.
func (s *Simulator) forgetEditTasks(ctx *simulator.Context, known, gone map[types.ManagedObjectReference]bool) {
	apart := &simulator.Context{}
	tm, _ := ctx.Map.Get(*s.model.ServiceContent.TaskManager).(*simulator.TaskManager)
	forget := map[types.ManagedObjectReference]bool{}
	owners := map[types.ManagedObjectReference]bool{}
	for _, o := range ctx.Map.AllReference("Task") {
		t, ok := o.(*simulator.Task)
		if !ok {
			continue
		}
		var entity *types.ManagedObjectReference
		var result types.ManagedObjectReference
		ctx.Map.WithLock(apart, t, func() {
			entity = t.Info.Entity
			result, _ = t.Info.Result.(types.ManagedObjectReference)
		})
		// a task of an object removed, or whose result is one (a VM's
		// creation, whose object is the folder)
		named := (entity != nil && gone[*entity]) || gone[result]
		if known[t.Self] && !named {
			continue
		}
		if !known[t.Self] {
			// the edit waited for each of its tasks; one it did not wait
			// for is not removed half done
			for done := false; !done; {
				ctx.Map.WithLock(apart, t, func() {
					done = t.Info.State == types.TaskInfoStateSuccess || t.Info.State == types.TaskInfoStateError
				})
			}
		}
		forget[t.Self] = true
		if entity != nil && !gone[*entity] {
			owners[*entity] = true
		}
	}
	if len(forget) == 0 {
		return
	}
	keep := func(list []types.ManagedObjectReference) []types.ManagedObjectReference {
		out := make([]types.ManagedObjectReference, 0, len(list))
		for _, r := range list {
			if !forget[r] {
				out = append(out, r)
			}
		}
		return out
	}
	for ref := range owners {
		if e, ok := ctx.Map.Get(ref).(mo.Entity); ok {
			ctx.Map.WithLock(apart, e, func() {
				if list := e.Entity().RecentTask; slices.ContainsFunc(list, func(r types.ManagedObjectReference) bool { return forget[r] }) {
					ctx.Map.Update(apart, e, []types.PropertyChange{{Name: "recentTask", Val: keep(list)}})
				}
			})
		}
	}
	if tm != nil {
		ctx.Map.WithLock(apart, tm, func() {
			ctx.Map.Update(apart, tm, []types.PropertyChange{{Name: "recentTask", Val: keep(tm.RecentTask)}})
		})
	}
	for _, ref := range sortedRefs(forget) {
		ctx.Map.Remove(ctx, ref)
	}
}

// reshapeSwitches gives each vDS the uplink names its datacenter's hosts
// now call for, as the builder does when it makes the switch.
func (s *Simulator) reshapeSwitches(ctx *simulator.Context) {
	for dc, refs := range s.dcs {
		dvs := refs.dvs
		if dvs == nil {
			continue
		}
		ctx.WithLock(dvs, func() {
			cfg, ok := dvs.Config.(*types.VMwareDVSConfigInfo)
			if !ok {
				return
			}
			// announced with the datacenter's other objects
			shapeSwitchConfig(cfg, dc)
		})
	}
}

// clustersChanged keeps Activity's own record of the inventory in step with
// an edit: the added clusters' VMs are its to act on, with their counts
// and space put as a rebuild's Restore puts them, and the removed clusters
// are forgotten with their load.
func (l *Life) clustersChanged(added []*ClusterRefs, removed []string) {
	ctx := l.as("")
	gone := map[string]bool{}
	for _, key := range removed {
		gone[key] = true
		delete(l.vms, key)
		delete(l.off, key)
	}
	if load, ok := l.reg.Get(loadRef).(*clusterLoad); ok && len(removed) > 0 {
		if m := load.m.Load(); m != nil {
			keep := map[types.ManagedObjectReference][2]float64{}
			live := map[types.ManagedObjectReference]bool{}
			for _, refs := range l.s.Clusters {
				live[refs.Ref] = true
			}
			for k, v := range *m {
				if live[k] {
					keep[k] = v
				}
			}
			load.m.Store(&keep)
		}
	}
	for _, refs := range added {
		idx := map[string]*lifeVM{}
		off := map[string]bool{}
		for i, vm := range refs.Cluster.VMs {
			idx[vm.Name] = &lifeVM{ref: refs.VMs[i], vm: vm}
			if vm.Role == scenario.RolePoweredOff {
				off[vm.Name] = true
			}
		}
		l.vms[refs.Cluster.Key] = idx
		l.off[refs.Cluster.Key] = off
		l.counts(ctx, refs)
		l.space(ctx, refs)
	}
}

// runningVMs are the references of a cluster's VMs as they are now,
// Activity's included, by key.
func (s *Simulator) runningVMs(refs *ClusterRefs) map[string]types.ManagedObjectReference {
	out := map[string]types.ManagedObjectReference{}
	if s.life != nil {
		for _, lv := range s.life.vms[refs.Cluster.Key] {
			out[lv.vm.Key] = lv.ref
		}
		return out
	}
	for i, vm := range refs.Cluster.VMs {
		out[vm.Key] = refs.VMs[i]
	}
	return out
}

// hasSize reports whether the running VM ref has vm's configured size.
func (s *Simulator) hasSize(ref types.ManagedObjectReference, vm *topology.VM) bool {
	ctx := s.model.Service.Context
	obj, ok := ctx.Map.Get(ref).(*simulator.VirtualMachine)
	if !ok {
		return false
	}
	same := false
	ctx.WithLock(obj, func() {
		same = obj.Config != nil && int(obj.Config.Hardware.NumCPU) == vm.CPUs && int(obj.Config.Hardware.MemoryMB) == vm.MemoryMB
	})
	return same
}

// takeHosts starts an edit of a cluster's hosts: the VMs and hosts that go
// are removed, the cluster's new generation takes the place of the running
// one, and the steps that make its new hosts, their local datastores and
// its new VMs are returned, to run in serial order with every other step.
// made collects the new VMs.
func (s *Simulator) takeHosts(ctx *simulator.Context, next *topology.Cluster, made map[*topology.VM]bool, gone map[types.ManagedObjectReference]bool) (*ClusterRefs, []step) {
	refs := s.Cluster(next.Key)
	old := refs.Cluster
	dc := s.dcs[old.Datacenter]
	ccr := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)

	// the VMs as they are now, Activity's included
	vmRef := s.runningVMs(refs)
	stay := map[string]bool{}
	for _, vm := range next.VMs {
		stay[vm.Key] = true
	}
	for _, key := range sortedKeys(vmRef) {
		if !stay[key] {
			s.removeVM(ctx, vmRef[key], gone)
		}
	}
	hostRef := map[string]types.ManagedObjectReference{}
	for i, h := range old.Hosts {
		hostRef[h.Key] = refs.Hosts[i]
	}
	stay = map[string]bool{}
	for _, h := range next.Hosts {
		stay[h.Key] = true
	}
	var leaving []types.ManagedObjectReference
	for _, h := range old.Hosts {
		if stay[h.Key] {
			continue
		}
		ref := hostRef[h.Key]
		leaving = append(leaving, ref)
		var stores []types.ManagedObjectReference
		if hs, ok := ctx.Map.Get(ref).(*simulator.HostSystem); ok {
			ctx.WithLock(hs, func() { stores = append(stores, hs.Datastore...) })
		}
		s.removeHost(ctx, dc, ref, gone)
		for _, d := range stores {
			ds, ok := ctx.Map.Get(d).(*simulator.Datastore)
			if !ok {
				continue
			}
			var mounted bool
			ctx.WithLock(ds, func() { mounted = len(ds.Host) > 0 })
			if !mounted {
				ctx.Map.RemoveReference(ctx, ccr, &ccr.Datastore, ds.Self)
				s.removeDatastore(ctx, dc, ds, gone)
			}
		}
		delete(s.hosts, h)
	}
	s.Env.Unregister(types.ManagedObjectReference{}, leaving)
	if ccr.EnvironmentBrowser != nil && len(leaving) > 0 {
		if b, ok := ctx.Map.Get(*ccr.EnvironmentBrowser).(*simulator.EnvironmentBrowser); ok {
			ctx.WithLock(b, func() {
				for i := range b.QueryConfigOptionDescriptorResponse.Returnval {
					d := &b.QueryConfigOptionDescriptorResponse.Returnval[i]
					for _, ref := range leaving {
						d.Host = without(d.Host, ref)
					}
				}
			})
		}
	}
	// vcsim's environment browser reads the version of every host of the
	// cluster when one joins, and knows no 9.x: the hosts that stay show
	// the template's product until finishCluster gives every host its own,
	// as they did when the cluster was built
	for _, h := range old.Hosts {
		if !stay[h.Key] {
			continue
		}
		if hs, ok := ctx.Map.Get(hostRef[h.Key]).(*simulator.HostSystem); ok && hs.Config != nil {
			ctx.WithLock(hs, func() {
				hs.Config.Product = esx.HostConfigInfo.Product
				hs.Summary.Config.Product = &hs.Config.Product
			})
		}
	}

	// the new generation, with the references of what stays in the order
	// a build makes them: by serial
	next.Datacenter = old.Datacenter
	for i, cl := range old.Datacenter.Clusters {
		if cl == old {
			old.Datacenter.Clusters[i] = next
		}
	}
	old.Carry(next)
	refs.Cluster = next
	refs.Hosts, refs.VMs = nil, nil
	var steps []step
	hosts := append([]*topology.Host(nil), next.Hosts...)
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].Serial < hosts[j].Serial })
	for _, h := range hosts {
		if ref, ok := hostRef[h.Key]; ok {
			refs.Hosts = append(refs.Hosts, ref)
			for oh, hs := range s.hosts {
				if oh.Key == h.Key {
					delete(s.hosts, oh)
					s.hosts[h] = hs
				}
			}
			continue
		}
		h := h
		steps = append(steps, step{serial: h.Serial, order: h.Serial, run: func() error { return s.createHost(ctx, refs, h) }, host: next.Key})
		for _, d := range h.Devices {
			d := d
			if !d.Claimed {
				steps = append(steps, step{serial: d.Serial, order: d.Serial, run: func() error { return s.createLocalDatastore(ctx, refs, h, d) }})
			}
		}
	}
	vms := append([]*topology.VM(nil), next.VMs...)
	sort.Slice(vms, func(i, j int) bool { return vms[i].Serial < vms[j].Serial })
	for _, vm := range vms {
		if ref, ok := vmRef[vm.Key]; ok {
			refs.VMs = append(refs.VMs, ref)
			continue
		}
		vm := vm
		made[vm] = true
		steps = append(steps, step{serial: vm.Serial, order: vm.Serial, run: func() error { return s.createVM(ctx, refs, vm) }, vm: next.Key})
	}
	return refs, steps
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// settleHosts finishes an edit of a cluster's hosts once finishCluster has
// placed its VMs: what the simulator keeps of each host and of each VM that
// stays points at the new generation, and a VM whose disks the number of
// hosts resized has them at the new size.
func (s *Simulator) settleHosts(ctx *simulator.Context, refs *ClusterRefs, made map[*topology.VM]bool) {
	cl := refs.Cluster
	s.Env.RegisterCluster(refs.Ref, cl)
	for i, ref := range refs.Hosts {
		h := cl.Hosts[i]
		hs := ctx.Map.Get(ref).(*simulator.HostSystem)
		s.hosts[h] = hs
		// the vSAN datastore's capacity follows the number of hosts
		ctx.WithLock(hs, func() {
			if hs.Config == nil || hs.Config.FileSystemVolume == nil {
				return
			}
			for j, m := range hs.Config.FileSystemVolume.MountInfo {
				if m.Volume != nil && m.Volume.GetHostFileSystemVolume().Type == "vsan" {
					hs.Config.FileSystemVolume.MountInfo[j] = vsanMount(cl)
				}
			}
		})
		s.Env.RegisterHost(ref, cl, h)
		if hs.ConfigManager.VsanSystem != nil {
			if vs, ok := ctx.Map.Get(*hs.ConfigManager.VsanSystem).(*HostVsanSystem); ok {
				ctx.WithLock(vs, func() { vs.host, vs.cluster = h, cl })
			}
		}
	}
	for i, vm := range cl.VMs {
		if made[vm] {
			continue
		}
		ref := refs.VMs[i]
		obj, ok := ctx.Map.Get(ref).(*simulator.VirtualMachine)
		if !ok {
			continue
		}
		ctx.WithLock(obj, func() { resizeDisks(obj, cl, vm, s.Env.Now()) })
		role := vm.Role
		if role == "" && vm.RightSized {
			role = roleRightSized
		}
		recordVM(ctx, ref, vm, role)
	}
}

// resizeDisks gives a VM's virtual disks the capacity its topology says,
// and its storage the figures that follow. Call under the VM's lock.
func resizeDisks(obj *simulator.VirtualMachine, cl *topology.Cluster, vm *topology.VM, at time.Time) {
	if obj.Config == nil {
		return
	}
	size := map[string]int64{}
	for _, d := range vm.Disks {
		size["["+cl.Datastore+"] "+d.Path] = d.CapacityKB
	}
	changed := false
	for _, dev := range obj.Config.Hardware.Device {
		disk, ok := dev.(*types.VirtualDisk)
		if !ok {
			continue
		}
		b, ok := disk.Backing.(types.BaseVirtualDeviceFileBackingInfo)
		if !ok {
			continue
		}
		if kb, ok := size[b.GetVirtualDeviceFileBackingInfo().FileName]; ok && disk.CapacityInKB != kb {
			disk.CapacityInKB = kb
			if disk.CapacityInBytes != 0 {
				disk.CapacityInBytes = kb << 10
			}
			if d := disk.DeviceInfo.GetDescription(); d != nil {
				d.Summary = kbSummary(kb)
			}
			changed = true
		}
	}
	if changed {
		shapeVMStorage(obj, cl, vm, at)
	}
}

// kbSummary is a disk's capacity as vcsim describes it: "1,048,576 KB".
func kbSummary(kb int64) string {
	digits := strconv.FormatInt(kb, 10)
	var b strings.Builder
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String() + " KB"
}

// clearAlarmStates takes out of every folder, datacenter and cluster the
// alarm states of the objects an edit removed, as they would not be there
// in a vCenter built without them.
func (s *Simulator) clearAlarmStates(ctx *simulator.Context, gone map[types.ManagedObjectReference]bool) {
	if len(gone) == 0 {
		return
	}
	for _, kind := range []string{"Folder", "Datacenter", "ClusterComputeResource"} {
		for _, o := range ctx.Map.AllReference(kind) {
			e, ok := o.(mo.Entity)
			if !ok {
				continue
			}
			ctx.WithLock(e, func() {
				me := e.Entity()
				keep := make([]types.AlarmState, 0, len(me.TriggeredAlarmState))
				for _, st := range me.TriggeredAlarmState {
					if !gone[st.Entity] {
						keep = append(keep, st)
					}
				}
				if len(keep) == len(me.TriggeredAlarmState) {
					return
				}
				status := types.ManagedEntityStatusGreen
				for _, st := range keep {
					if st.OverallStatus == types.ManagedEntityStatusRed {
						status = types.ManagedEntityStatusRed
						break
					}
				}
				updateLife(ctx, e, []types.PropertyChange{{Name: "triggeredAlarmState", Val: keep}, {Name: "overallStatus", Val: status}})
			})
		}
	}
}

// announceEdit tells waiting tools what an edit changed on objects that
// were there before it: the finishing steps set them as the builder does,
// without a word to the property collector, and vcsim adds to lists (a
// folder's children, a datacenter's datastores) without one too. Objects
// the edit made need nothing: a wait's rounds hold the gate, so a wait
// reads a new object whole when it first sees it. Each datacenter an edit
// touched has its folders, its switch and its portgroups announced; each
// cluster whose hosts changed, every object of it.
func (s *Simulator) announceEdit(ctx *simulator.Context, dcs map[*topology.Datacenter]bool, edited []*ClusterRefs, before map[types.ManagedObjectReference]bool) {
	var objs []mo.Reference
	add := func(ref types.ManagedObjectReference) {
		if !before[ref] {
			return
		}
		if o := ctx.Map.Get(ref); o != nil {
			objs = append(objs, o)
		}
	}
	for dc := range dcs {
		refs := s.dcs[dc]
		if refs == nil {
			continue
		}
		add(refs.dc.Self)
		for _, f := range []*simulator.Folder{refs.hostFolder, refs.vmFolder, refs.dsFolder, refs.netFolder} {
			if f != nil {
				add(f.Self)
			}
		}
		if refs.dvs != nil {
			add(refs.dvs.Self)
		}
		for _, pg := range refs.pgs {
			add(pg.Self)
		}
	}
	for _, refs := range edited {
		add(refs.Ref)
		if ccr, ok := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource); ok {
			var stores []types.ManagedObjectReference
			ctx.WithLock(ccr, func() { stores = append(stores, ccr.Datastore...) })
			for _, d := range stores {
				add(d)
			}
			if ccr.ResourcePool != nil {
				for _, p := range s.poolTree(ctx, *ccr.ResourcePool) {
					add(p)
				}
			}
		}
		for _, ref := range refs.Hosts {
			add(ref)
		}
		for _, ref := range refs.VMs {
			add(ref)
		}
	}
	if tm := s.model.ServiceContent.TaskManager; tm != nil {
		add(*tm)
	}
	for _, o := range objs {
		announce(ctx, o)
	}
}

// hostsChanged is Restore for the clusters whose hosts an edit changed:
// Activity's record of their VMs starts again from the new generation, as
// it does on a rebuilt vCenter, and what Activity had done is put back.
func (l *Life) hostsChanged(edited []*ClusterRefs, live Live) {
	if len(edited) == 0 {
		return
	}
	ctx := l.as("")
	off := map[string]bool{}
	for _, k := range live.Off {
		off[k] = true
	}
	maint := map[string]bool{}
	for _, k := range live.Maintenance {
		maint[k] = true
	}
	for _, refs := range edited {
		idx := map[string]*lifeVM{}
		offs := map[string]bool{}
		for i, vm := range refs.Cluster.VMs {
			idx[vm.Name] = &lifeVM{ref: refs.VMs[i], vm: vm}
			if vm.Role == scenario.RolePoweredOff {
				offs[vm.Name] = true
			}
		}
		l.vms[refs.Cluster.Key] = idx
		l.off[refs.Cluster.Key] = offs
		l.restoreCluster(ctx, refs, live, off, maint)
	}
}

// powerChanged brings Activity's record of which VMs are off in step with
// the VMs, on the clusters the edit did not reshape (those it did were
// restored from the VMs already), and recounts a cluster whose record
// changed: a tool's power change, which a rebuild reads the same way.
func (l *Life) powerChanged(edited []*ClusterRefs) {
	ctx := l.as("")
	reshaped := map[*ClusterRefs]bool{}
	for _, refs := range edited {
		reshaped[refs] = true
	}
	for _, refs := range l.s.Clusters {
		if reshaped[refs] {
			continue
		}
		key := refs.Cluster.Key
		changed := false
		for name, lv := range l.vms[key] {
			obj, ok := l.reg.Get(lv.ref).(*simulator.VirtualMachine)
			if !ok {
				continue
			}
			var off bool
			ctx.WithLock(obj, func() { off = obj.Runtime.PowerState == types.VirtualMachinePowerStatePoweredOff })
			if off != l.off[key][name] {
				changed = true
				if off {
					if l.off[key] == nil {
						l.off[key] = map[string]bool{}
					}
					l.off[key][name] = true
				} else {
					delete(l.off[key], name)
				}
			}
		}
		if changed {
			l.counts(ctx, refs)
		}
	}
}

// emptyDatacenterNetworks gives a datacenter the edit left with no cluster
// the network list a build gives one: its network folder's networks,
// switch and portgroups, in order. (When hosts join the switch, vcsim
// appends to a list that shares the datacenter's, which a build with
// clusters keeps, and an edit that keeps clusters keeps too.)
func (s *Simulator) emptyDatacenterNetworks(ctx *simulator.Context) {
	for dc, refs := range s.dcs {
		if len(dc.Clusters) > 0 {
			continue
		}
		var list []types.ManagedObjectReference
		ctx.WithLock(refs.netFolder, func() {
			for _, ref := range refs.netFolder.ChildEntity {
				switch ref.Type {
				case "Network", "DistributedVirtualSwitch", "VmwareDistributedVirtualSwitch", "DistributedVirtualPortgroup":
					list = append(list, ref)
				}
			}
		})
		ctx.WithLock(refs.dc, func() {
			if !slices.Equal(list, refs.dc.Network) {
				ctx.Map.Update(ctx, refs.dc, []types.PropertyChange{{Name: "network", Val: list}})
			}
		})
	}
}

// orderVMFolders lists each touched datacenter's VMs in its VM folder in
// serial order, the order a build makes them in: a VM made again in place
// with the number of one removed was put at the end.
func (s *Simulator) orderVMFolders(ctx *simulator.Context, dcs map[*topology.Datacenter]bool) {
	serial := map[types.ManagedObjectReference]int{}
	for _, refs := range s.Clusters {
		if !dcs[refs.Cluster.Datacenter] {
			continue
		}
		if len(refs.VMs) == len(refs.Cluster.VMs) {
			for i, vm := range refs.Cluster.VMs {
				serial[refs.VMs[i]] = vm.Serial
			}
		}
		if s.life != nil {
			for _, v := range s.life.vms[refs.Cluster.Key] {
				serial[v.ref] = v.vm.Serial
			}
		}
	}
	for dc := range dcs {
		refs := s.dcs[dc]
		if refs == nil || refs.vmFolder == nil {
			continue
		}
		f := refs.vmFolder
		ctx.WithLock(f, func() {
			var at []int
			var vms []types.ManagedObjectReference
			for i, ref := range f.ChildEntity {
				if _, ok := serial[ref]; ok {
					at = append(at, i)
					vms = append(vms, ref)
				}
			}
			sort.SliceStable(vms, func(i, j int) bool { return serial[vms[i]] < serial[vms[j]] })
			list := slices.Clone(f.ChildEntity)
			for k, i := range at {
				list[i] = vms[k]
			}
			if !slices.Equal(list, f.ChildEntity) {
				ctx.Map.Update(ctx, f, []types.PropertyChange{{Name: "childEntity", Val: list}})
			}
		})
	}
}

// Get is the object of a reference, or nil if there is none.
func (s *Simulator) Get(ref types.ManagedObjectReference) mo.Reference {
	return s.model.Service.Context.Map.Get(ref)
}
