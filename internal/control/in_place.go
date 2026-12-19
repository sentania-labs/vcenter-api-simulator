package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// Four changes are made to the running vCenter in place instead of by a
// rebuild: adding a cluster, removing one, adding hosts to a cluster and
// removing hosts from one. Tools stay signed in and their waits go on; the
// vCenter that is left reads, to a client, as the one a rebuild would have
// built. A change that is not provably one of the four, or mixes one with
// anything else, is rebuilt as before.

// inPlace is the edit a scenario change makes in place, when it is one:
// clusters that come and go, or clusters whose hosts do.
type inPlace struct {
	add, remove, hosts []string
}

// inPlaceEdit reports the edit that takes old to next in place: clusters
// added to or removed from datacenters, or hosts added to or removed from
// clusters, in datacenters that have no NFS or iSCSI storage, with nothing
// else changed. ok is false for any other change. That the hosts and VMs a
// host edit keeps are the same is for the simulator to prove, on the
// topology: it refuses the edit otherwise.
func inPlaceEdit(old, next *scenario.Scenario) (e inPlace, ok bool) {
	if old.Seed != next.Seed || len(old.Datacenters) != len(next.Datacenters) {
		return e, false
	}
	had, has := map[string]bool{}, map[string]bool{}
	for _, k := range old.ClusterKeys() {
		had[k] = true
	}
	for _, k := range next.ClusterKeys() {
		has[k] = true
		if !had[k] {
			e.add = append(e.add, k)
		}
	}
	for _, k := range old.ClusterKeys() {
		if !has[k] {
			e.remove = append(e.remove, k)
		}
	}
	// a cluster whose hosts change is one whose own part of the scenario
	// does: its override, the hosts of it named removed, their versions
	if len(e.add)+len(e.remove) == 0 {
		for _, k := range next.ClusterKeys() {
			if clusterPart(old, k) != clusterPart(next, k) {
				e.hosts = append(e.hosts, k)
			}
		}
		if len(e.hosts) == 0 {
			return e, false
		}
	}
	a, b := Strip(old), Strip(next)
	touched := map[string]bool{}
	for _, k := range append(append(append([]string(nil), e.add...), e.remove...), e.hosts...) {
		touched[k] = true
	}
	for i := range b.Datacenters {
		dc := b.Datacenters[i]
		if dc.Name != a.Datacenters[i].Name {
			return e, false
		}
		if len(dc.NFS) > 0 || len(dc.ISCSI) > 0 || len(a.Datacenters[i].NFS) > 0 || len(a.Datacenters[i].ISCSI) > 0 {
			for k := range touched {
				if dcOf(k) == dc.Name {
					return e, false
				}
			}
		}
		// an added cluster takes a number the datacenter never had
		for _, k := range e.add {
			if dcOf(k) == dc.Name {
				if n := clusterNumber(k); n <= a.Datacenters[i].Clusters {
					return e, false
				}
			}
		}
		b.Datacenters[i].Clusters = a.Datacenters[i].Clusters
	}
	// a removed cluster is named in Removed, and its overrides go
	for _, k := range e.remove {
		if !slices.Contains(b.Removed, k) {
			return e, false
		}
	}
	drop := func(sc *scenario.Scenario) {
		var keep []scenario.ClusterOverride
		for _, o := range sc.Clusters {
			if !touched[o.Key] {
				keep = append(keep, o)
			}
		}
		sc.Clusters = keep
		var removed []string
		for _, k := range sc.Removed {
			if !touched[k] && !touched[clusterOfHost(k)] {
				removed = append(removed, k)
			}
		}
		sc.Removed = removed
		for key := range sc.HostVersions {
			if touched[clusterOfHost(key)] {
				delete(sc.HostVersions, key)
			}
		}
		if len(sc.HostVersions) == 0 {
			sc.HostVersions = nil
		}
	}
	drop(a)
	drop(b)
	if topologyForm(a) != topologyForm(b) {
		return e, false
	}
	return e, true
}

// clusterPart is what of a scenario belongs to one cluster alone.
func clusterPart(sc *scenario.Scenario, key string) string {
	var part struct {
		O        *scenario.ClusterOverride
		Removed  []string
		Versions map[string]scenario.Version
	}
	for i := range sc.Clusters {
		if sc.Clusters[i].Key == key {
			part.O = &sc.Clusters[i]
		}
	}
	for _, k := range sc.Removed {
		if clusterOfHost(k) == key {
			part.Removed = append(part.Removed, k)
		}
	}
	for k, v := range sc.HostVersions {
		if clusterOfHost(k) == key {
			if part.Versions == nil {
				part.Versions = map[string]scenario.Version{}
			}
			part.Versions[k] = v
		}
	}
	b, _ := json.Marshal(part)
	return string(b)
}

// errNotRestored is a change that failed part way through the running
// vCenter, when neither the change nor the vCenter as it was could be
// built in its place.
var errNotRestored = errors.New("the vCenter could not be rebuilt, so the simulator is paused; restart it to build the environment as it was saved")

// recoverEdit replaces a vCenter an edit in place left part made, which is
// never served: by a rebuild of the edit, else of the scenario as it was,
// both from what the vCenter was before the edit (was). If neither can be
// built, the API is paused until a restart builds what was saved, which
// is the scenario as it was. c.mu is held.
func (c *Controller) recoverEdit(old *running, next *scenario.Scenario, was *origin, cause error) (bool, error) {
	if c.stopping.Load() {
		c.halt()
		return false, errors.New("the simulator was stopped before the change was finished")
	}
	log.Printf("control: the change could not be made in place, so the vCenter is rebuilt: %v", cause)
	rebuilt, err := c.rebuildFrom(old, next, false, was)
	if err == nil {
		return rebuilt, nil
	}
	log.Printf("control: the changed vCenter could not be built either, so the one before the change is: %v", err)
	if _, back := c.rebuildFrom(old, old.sc, false, was); back == nil {
		return false, fmt.Errorf("the change could not be made: %w", err)
	}
	c.halt()
	return false, fmt.Errorf("the change could not be made (%v): %w", err, errNotRestored)
}

// halt pauses the API for good: what it would serve is part changed. c.mu
// is held.
func (c *Controller) halt() {
	c.broken = true
	if !c.paused.Swap(true) {
		c.pausedAt = c.now()
	}
	c.addHistory("Simulator paused: a change failed part way and the vCenter could not be rebuilt. Restart the simulator.")
}

// mayApplyInPlace refuses, with c.mu held, an edit that may no longer be
// made to the running vCenter: the simulator was stopped, or the vCenter
// moved on since the change was planned, as a rebuild refuses to swap in.
// Only a tool's license marker may have moved; it is kept.
func (c *Controller) mayApplyInPlace(old *running, next *scenario.Scenario) error {
	if c.stopping.Load() {
		return errors.New("the simulator was stopped before the change was finished")
	}
	cur := c.applied()
	if cur == old {
		return nil
	}
	if !onlyLicenseMarkerMoved(old.sc, cur.sc) {
		return errors.New("the environment changed while the new one was being built, so it was not swapped in")
	}
	if !sim.SameLicenseManager(next.Licensing.Manager, old.sc.Licensing.Manager) {
		return errors.New("a tool changed the license marker while the new environment was being built, and this change sets the marker too, so it was not swapped in")
	}
	next.Licensing.Manager = cur.sc.Licensing.Manager
	return nil
}

// dcOf is the datacenter of a cluster key ("dc-01/cluster-03").
func dcOf(key string) string {
	for i := len(key) - 1; i >= 0; i-- {
		if key[i] == '/' {
			return key[:i]
		}
	}
	return ""
}

func clusterNumber(key string) int {
	var n int
	if _, err := fmt.Sscanf(key[len(dcOf(key))+1:], "cluster-%d", &n); err != nil {
		return -1
	}
	return n
}

// clusterOfHost is the cluster key of a host key ("dc-01/cluster-03/esx02").
func clusterOfHost(key string) string { return dcOf(key) }

// applyInPlace makes an edit in place. c.mu is held, and is held again on
// return, but not while the vCenter is changed: the change is in progress
// then, as for a rebuild. A failure part way leaves a vCenter that is not
// what either scenario says, so it is replaced by a rebuild of next.
func (c *Controller) applyInPlace(old *running, next *scenario.Scenario, e inPlace) (bool, error) {
	newReg := c.reg.Clone()
	topo := topology.Generate(next, newReg)
	if err := validateHostVersionTargets(next, topo); err != nil {
		return false, err
	}
	for _, cl := range topo.Clusters() {
		if !cl.VSAN() {
			return false, scenario.ErrNoVSANSupport
		}
	}
	edit := sim.Edit{Topology: topo, Registry: newReg, Add: e.add, Remove: e.remove, Hosts: e.hosts}
	// what the simulator cannot prove is the same is rebuilt, before
	// anything starts
	if err := old.sim.CheckEdit(edit); err != nil {
		log.Printf("control: the change is made by a rebuild: %v", err)
		return c.rebuild(old, next, false)
	}
	what := c.applying
	if what == "" {
		what = "A change to the environment"
	}
	c.changing = &changeRun{What: what, Started: c.now()}
	c.mu.Unlock()
	start := time.Now()
	var err error
	if buildHook != nil {
		// as at the start of a build: nothing has changed yet
		err = buildHook()
	}
	c.mu.Lock()
	// what fell due meanwhile is done after the change, each once, as
	// after a build: faults that ran out are cleared, then scheduled
	// changes run
	defer func() {
		c.sweep()
		c.runDueLater()
	}()
	if err == nil {
		err = c.mayApplyInPlace(old, next)
	}
	if err != nil {
		c.changing = nil
		return false, err
	}
	// what a rebuild carries over, read before the edit changes anything:
	// if it fails part way, the vCenter it leaves is never what is carried
	was := originOf(old)
	// with c.mu held: the console reads the topology the edit changes. The
	// edit takes a fraction of a second, where a build took as long as a
	// start-up; the simulator calls back into the controller only for
	// tools' requests, which wait while it runs
	err = old.sim.Apply(edit)
	took := time.Since(start)
	c.changing = nil
	if err != nil {
		return c.recoverEdit(old, next, was, err)
	}
	c.buildMs = took.Milliseconds()
	// only a tool's license marker can move meanwhile (see applyScenario);
	// the vCenter has the edit already, so the marker is kept either way
	if cur := c.applied(); cur != old {
		next.Licensing.Manager = cur.sc.Licensing.Manager
	}
	old.sim.Env.Knobs.Set(next.Faults, next.Latency)
	old.sim.Env.Knobs.SetConditions(next.Conditions)
	old.sim.SetLicensing(next.Licensing)
	nr := &running{version: old.version + 1, at: c.now(), sc: next, topo: old.topo, sim: old.sim}
	dropUnusedVMSizes(nr)
	c.reg = newReg
	if c.life != nil {
		// as carryLife does for a rebuild
		if c.lifeSetUp {
			// in the running cluster, whose number Activity takes next,
			// and in the scenario, which a restart takes it from
			for _, cl := range nr.topo.Clusters() {
				if h := was.high[cl.Key]; h > cl.VMHigh {
					cl.VMHigh = h
					override(nr.sc, cl.Key).VMHigh = h
				}
			}
		}
		_, _, after, _ := nr.topo.Counts()
		c.life.Settings.MinVMs = max(0, c.life.Settings.MinVMs+after-was.vms)
		c.life.Settings.MaxVMs = max(c.life.Settings.MinVMs, c.life.Settings.MaxVMs+after-was.vms)
		w := nr.sim.Life()
		c.life.Reconcile(w)
		c.life.Load(w)
		c.lifeDirty = true
	}
	c.cur.Store(nr)
	c.syncConditions(nr)
	c.armExpiry()
	c.save()
	c.saveLife(true)
	return false, nil
}

// applyEdit is applyScenario for a change that may be made in place.
func (c *Controller) applyEdit(next *scenario.Scenario) (bool, error) {
	c.inPlaceOK = true
	defer func() { c.inPlaceOK = false }()
	return c.applyScenario(next, false)
}
