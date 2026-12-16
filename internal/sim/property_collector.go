package sim

import (
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// vcsim removes absent optional properties from the first page, but not
// continuation pages. DynamicProperty.val is required by VMware's clients.
// Keep the same omission rule on every page, including session collectors.
type propertyCollector struct {
	simulator.PropertyCollector
	active  *simulator.PropertyCollector
	waitMu  sync.Mutex
	stateMu sync.RWMutex
	// destroyed is set, under waitMu, by DestroyPropertyCollector.
	destroyed bool
	// Wake-ups for parked empty-version waits. vcsim gives every session
	// its own instance of the default collector, so this state is per
	// session and collector. Each channel is closed to wake every wait
	// parked on it, then replaced.
	wakeMu   sync.Mutex
	filtered chan struct{}
	canceled chan struct{}
	// closed is set on the default collector New registers; Close closes
	// it so parked waits answer before the server stops.
	closed chan struct{}
}

type wakeups struct{ filtered, canceled <-chan struct{} }

func (p *propertyCollector) wakeups() wakeups {
	p.wakeMu.Lock()
	defer p.wakeMu.Unlock()
	if p.filtered == nil {
		p.filtered = make(chan struct{})
	}
	if p.canceled == nil {
		p.canceled = make(chan struct{})
	}
	return wakeups{p.filtered, p.canceled}
}

// wake wakes every wait parked on *ch.
func (p *propertyCollector) wake(ch *chan struct{}) {
	p.wakeMu.Lock()
	defer p.wakeMu.Unlock()
	if *ch != nil {
		close(*ch)
		*ch = nil
	}
}

// govmomi tracks objects already sent inside each filter, and retains pending
// pages before checking the version. A fresh empty version restarts both. Use
// its public filter constructor to reset that private state, then restore the
// original identities so clients can still retrieve and destroy their filters.
func (p *propertyCollector) restartSnapshot(ctx *simulator.Context) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	filters := append([]types.ManagedObjectReference(nil), p.delegate().Filter...)
	ctx.Map.RemoveHandler(p.delegate())
	p.active = &simulator.PropertyCollector{PropertyCollector: mo.PropertyCollector{Self: p.Self}}
	for _, ref := range filters {
		old, ok := ctx.Session.Get(ref).(*simulator.PropertyFilter)
		if !ok {
			continue
		}
		response := p.active.CreateFilter(ctx, &types.CreateFilter{This: p.Self, Spec: old.Spec, PartialUpdates: old.PartialUpdates}).(*methods.CreateFilterBody)
		freshRef := response.Res.Returnval
		fresh := ctx.Session.Get(freshRef).(*simulator.PropertyFilter)
		ctx.Map.RemoveHandler(fresh)
		ctx.Session.Remove(ctx, freshRef)
		fresh.Self = ref
		ctx.Session.Put(fresh)
		ctx.Map.AddHandler(fresh)
		p.active.Filter[len(p.active.Filter)-1] = ref
	}
}

func (p *propertyCollector) delegate() *simulator.PropertyCollector {
	if p.active != nil {
		return p.active
	}
	return &p.PropertyCollector
}

// Property reads must see the live delegate's filter list, including filters
// destroyed directly through their stable references.
func (p *propertyCollector) Get() mo.Reference {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate()
}

// Cancellation can arrive while a wait is in progress. Keep the delegate
// alive through the call instead of overwriting a mutex used by its handlers.
func (p *propertyCollector) CancelWaitForUpdates(req *types.CancelWaitForUpdates) soap.HasFault {
	p.wake(&p.canceled)
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate().CancelWaitForUpdates(req)
}

func (p *propertyCollector) CreateFilter(ctx *simulator.Context, req *types.CreateFilter) soap.HasFault {
	p.stateMu.Lock()
	response := p.delegate().CreateFilter(ctx, req)
	p.stateMu.Unlock()
	if response.Fault() == nil {
		p.wake(&p.filtered)
	}
	return response
}

func (p *propertyCollector) DestroyPropertyCollector(ctx *simulator.Context, req *types.DestroyPropertyCollector) soap.HasFault {
	p.waitMu.Lock()
	p.destroyed = true
	p.waitMu.Unlock()
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate().DestroyPropertyCollector(ctx, req)
}

func (p *propertyCollector) ContinueRetrievePropertiesEx(ctx *simulator.Context, req *types.ContinueRetrievePropertiesEx) soap.HasFault {
	response := p.PropertyCollector.ContinueRetrievePropertiesEx(ctx, req)
	if body, ok := response.(*methods.ContinueRetrievePropertiesExBody); ok && body.Res != nil {
		addClusterProperties(ctx, nil, body.Res.Returnval.Objects)
		shapeProperties(ctx, body.Res.Returnval.Objects)
	}
	return response
}
func (p *propertyCollector) RetrievePropertiesEx(ctx *simulator.Context, req *types.RetrievePropertiesEx) soap.HasFault {
	response := p.PropertyCollector.RetrievePropertiesEx(ctx, req)
	if body, ok := response.(*methods.RetrievePropertiesExBody); ok && body.Res != nil && body.Res.Returnval != nil {
		addClusterProperties(ctx, req.SpecSet, body.Res.Returnval.Objects)
		shapeProperties(ctx, body.Res.Returnval.Objects)
	}
	return response
}
func (p *propertyCollector) RetrieveProperties(ctx *simulator.Context, req *types.RetrieveProperties) soap.HasFault {
	response := p.PropertyCollector.RetrieveProperties(ctx, req)
	if body, ok := response.(*methods.RetrievePropertiesBody); ok && body.Res != nil {
		addClusterProperties(ctx, req.SpecSet, body.Res.Returnval)
		shapeProperties(ctx, body.Res.Returnval)
	}
	return response
}
func (p *propertyCollector) CreatePropertyCollector(ctx *simulator.Context, _ *types.CreatePropertyCollector) soap.HasFault {
	collector := &propertyCollector{}
	collector.Self = types.ManagedObjectReference{Type: "PropertyCollector"}
	ref := ctx.Session.Put(collector).Reference()
	return &methods.CreatePropertyCollectorBody{Res: &types.CreatePropertyCollectorResponse{Returnval: ref}}
}

// addClusterProperties gives a cluster the properties a real vCenter has and
// the vendored model lacks or leaves unset, with the values the Fetch answer
// gives: named in a pathSet or listed by all=true they are present, not
// missing. A page that continues an earlier retrieval has no spec to read, so
// there only a name reported as missing is answered.
func addClusterProperties(ctx *simulator.Context, specs []types.PropertyFilterSpec, objects []types.ObjectContent) {
	const typ = "ClusterComputeResource"
	named := func(name string) bool {
		for _, spec := range specs {
			for _, ps := range spec.PropSet {
				if ps.Type != typ {
					continue
				}
				if ps.All != nil && *ps.All {
					return true
				}
				for _, path := range ps.PathSet {
					if path == name {
						return true
					}
				}
			}
		}
		return false
	}
	names := []string{}
	for name := range fixedProperties[typ] {
		names = append(names, name)
	}
	for name := range propertyAliases[typ] {
		names = append(names, name)
	}
	sort.Strings(names)
	for i := range objects {
		o := &objects[i]
		if o.Obj.Type != typ {
			continue
		}
		for _, name := range names {
			wanted := named(name)
			missing := o.MissingSet[:0:0]
			for _, m := range o.MissingSet {
				if m.Path == name {
					wanted = true
					continue
				}
				missing = append(missing, m)
			}
			if !wanted {
				continue
			}
			o.MissingSet = missing
			var val any
			if fixed, ok := fixedProperties[typ][name]; ok {
				val, _ = strconv.ParseBool(fixed.text)
			} else {
				val = clusterPropertyValue(ctx, o, propertyAliases[typ][name])
			}
			if val == nil {
				continue
			}
			prop := types.DynamicProperty{Name: name, Val: val}
			replaced := false
			for k := range o.PropSet {
				if o.PropSet[k].Name == name {
					o.PropSet[k], replaced = prop, true
				}
			}
			if !replaced {
				o.PropSet = append(o.PropSet, prop)
			}
		}
	}
}

// clusterPropertyValue is the value of another property of the same cluster:
// the one already in the answer, or else the object's own.
func clusterPropertyValue(ctx *simulator.Context, o *types.ObjectContent, name string) any {
	for _, prop := range o.PropSet {
		if prop.Name == name && !absentProperty(prop.Val) {
			return prop.Val
		}
	}
	if name != "summary" {
		return nil
	}
	var val any
	if cluster, ok := ctx.Map.Get(o.Obj).(*simulator.ClusterComputeResource); ok {
		ctx.Map.WithLock(ctx, cluster, func() {
			if sum, ok := cluster.Summary.(*types.ClusterComputeResourceSummary); ok && sum != nil {
				c := *sum
				val = &c
			}
		})
	}
	return val
}

func shapeProperties(ctx *simulator.Context, objects []types.ObjectContent) {
	var state *performanceState
	var frame map[perfRef]workload
	var perf *storagePerformance
	for _, obj := range objects {
		if obj.Obj.Type != "HostSystem" && obj.Obj.Type != "VirtualMachine" && obj.Obj.Type != "ClusterComputeResource" {
			continue
		}
		for _, prop := range obj.PropSet {
			if prop.Name == "summary" || prop.Name == "summaryEx" || strings.HasPrefix(prop.Name, "summary.quickStats") || strings.HasPrefix(prop.Name, "summary.usageSummary") {
				perf, _ = ctx.Map.Get(types.ManagedObjectReference{Type: "PerformanceManager", Value: "PerfMgr"}).(*storagePerformance)
				if perf != nil {
					state = readPerformanceState(ctx)
					frame = state.sample(perf.seed, perf.now().Truncate(20*time.Second))
				}
				break
			}
		}
		if state != nil {
			break
		}
	}

	for i := range objects {
		o := &objects[i]
		props := o.PropSet[:0]
		for _, prop := range o.PropSet {
			if absentProperty(prop.Val) {
				continue
			}
			// The backing directory is private to vcsim's file operations. A
			// collector sees the public datastore URL, just as in summary.url.
			if o.Obj.Type == "Datastore" {
				if ds, ok := ctx.Map.Get(o.Obj).(*simulator.Datastore); ok {
					ctx.Map.WithLock(ctx, ds, func() {
						switch v := prop.Val.(type) {
						case *types.VsanDatastoreInfo:
							clone := *v
							clone.Url = ds.Summary.Url
							prop.Val = &clone
						case types.VsanDatastoreInfo:
							v.Url = ds.Summary.Url
							prop.Val = v
						case string:
							if prop.Name == "info.url" {
								prop.Val = ds.Summary.Url
							}
						}
					})
				}
			}
			if state != nil {
				if n := state.nodes[o.Obj]; n != nil && (o.Obj.Type == "VirtualMachine" || o.Obj.Type == "HostSystem" || o.Obj.Type == "ClusterComputeResource") {
					prop = quickStatsProperty(prop, n, frame[o.Obj], perf.now())
				}
			}
			props = append(props, prop)
		}
		o.PropSet = props
	}
}
func absentProperty(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	return (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil()
}

func (p *propertyCollector) WaitForUpdates(ctx *simulator.Context, req *types.WaitForUpdates) soap.HasFault {
	response := p.WaitForUpdatesEx(ctx, &types.WaitForUpdatesEx{This: req.This, Version: req.Version})
	body := response.(*methods.WaitForUpdatesExBody)
	result := &methods.WaitForUpdatesBody{Fault_: body.Fault_}
	if body.Res != nil && body.Res.Returnval != nil {
		result.Res = &types.WaitForUpdatesResponse{Returnval: *body.Res.Returnval}
	} else if result.Fault_ == nil {
		// WaitForUpdates has no empty answer. A parked wait that runs out
		// its cap answers the bare version vcsim gave before.
		result.Res = &types.WaitForUpdatesResponse{Returnval: types.UpdateSet{Version: "-"}}
	}
	return result
}

func (p *propertyCollector) WaitForUpdatesEx(ctx *simulator.Context, req *types.WaitForUpdatesEx) soap.HasFault {
	var wake wakeups
	if req.Version == "" {
		// A resync must not queue behind an orphaned incremental long poll.
		// Serialize delegate replacement, cancel its old wait, and retain the
		// selected delegate without holding this lock across a blocking call.
		// Take the wake-ups after that cancel and before the snapshot, so a
		// filter created meanwhile still wakes a parked wait.
		p.waitMu.Lock()
		p.CancelWaitForUpdates(&types.CancelWaitForUpdates{This: req.This})
		wake = p.wakeups()
		p.restartSnapshot(ctx)
	}
	p.stateMu.RLock()
	delegate := p.delegate()
	p.stateMu.RUnlock()
	if req.Version == "" {
		p.waitMu.Unlock()
	}
	response := shapeResponse(ctx, delegate.WaitForUpdatesEx(ctx, req))
	if req.Version == "" && emptySnapshot(response) {
		return p.park(ctx, req, wake)
	}
	return response
}

func shapeResponse(ctx *simulator.Context, response soap.HasFault) soap.HasFault {
	if body, ok := response.(*methods.WaitForUpdatesExBody); ok && body.Res != nil {
		shapeUpdates(ctx, body.Res.Returnval)
	}
	return response
}

// emptySnapshot reports a first answer with nothing in it: no filter, or
// filters that match no object.
func emptySnapshot(response soap.HasFault) bool {
	body, ok := response.(*methods.WaitForUpdatesExBody)
	if !ok || body.Fault_ != nil || body.Res == nil || body.Res.Returnval == nil {
		return false
	}
	set := body.Res.Returnval
	return len(set.FilterSet) == 0 && (set.Truncated == nil || !*set.Truncated)
}

// emptyWaitCap bounds a parked wait. Answering empty before the client's
// maxWaitSeconds is valid: the client asks again.
var emptyWaitCap atomic.Int64

func init() { emptyWaitCap.Store(int64(30 * time.Second)) }

// park holds an empty-version wait whose snapshot held nothing, as a real
// vCenter does, instead of answering at once with a bare version, which
// VMware's Java client re-asks in a tight loop. It answers without
// returnval after min(maxWaitSeconds, cap) (no maxWaitSeconds: the cap; 0:
// at once) or when the simulator closes; with RequestCanceled on
// CancelWaitForUpdates; and when a filter is created on this collector it
// takes the snapshot again and answers it if it has data. It does not call
// into vcsim otherwise, so an object entering an existing filter is only
// seen on the client's next call.
func (p *propertyCollector) park(ctx *simulator.Context, req *types.WaitForUpdatesEx, wake wakeups) soap.HasFault {
	empty := &methods.WaitForUpdatesExBody{Res: &types.WaitForUpdatesExResponse{}}
	limit := time.Duration(emptyWaitCap.Load())
	if req.Options != nil && req.Options.MaxWaitSeconds != nil {
		switch max := *req.Options.MaxWaitSeconds; {
		case max == 0:
			return empty
		case max > 0 && time.Duration(max)*time.Second < limit:
			limit = time.Duration(max) * time.Second
		}
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	closed := closedChannel(ctx)
	for {
		select {
		case <-timer.C:
			if !sessionActive(ctx) {
				return notAuthenticated()
			}
			return empty
		case <-closed:
			return empty
		case <-wake.canceled:
			return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.RequestCanceled))}
		case <-wake.filtered:
			if hook := filterWakeHook.Load(); hook != nil {
				(*hook)()
			}
			if !sessionActive(ctx) {
				return notAuthenticated()
			}
			// The same steps as a first wait, without cancelling this one.
			// A destroy or cancel that came meanwhile wins: under waitMu
			// before the snapshot, and again after it.
			p.waitMu.Lock()
			if fault := p.wakeOutcome(req, wake); fault != nil {
				p.waitMu.Unlock()
				return fault
			}
			wake.filtered = p.wakeups().filtered
			p.restartSnapshot(ctx)
			p.stateMu.RLock()
			delegate := p.delegate()
			p.stateMu.RUnlock()
			p.waitMu.Unlock()
			response := shapeResponse(ctx, delegate.WaitForUpdatesEx(ctx, req))
			p.waitMu.Lock()
			if p.destroyed {
				// Destroy removed the listener before vcsim's snapshot
				// added it back.
				ctx.Map.RemoveHandler(delegate)
			}
			fault := p.wakeOutcome(req, wake)
			p.waitMu.Unlock()
			if fault != nil {
				return fault
			}
			if !emptySnapshot(response) {
				return response
			}
		}
	}
}

// wakeOutcome is the answer a filter wake must give instead of a snapshot:
// the collector was destroyed, or the wait was cancelled. Call it holding
// waitMu.
func (p *propertyCollector) wakeOutcome(req *types.WaitForUpdatesEx, wake wakeups) soap.HasFault {
	if p.destroyed {
		return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", &types.ManagedObjectNotFound{Obj: req.This})}
	}
	select {
	case <-wake.canceled:
		return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.RequestCanceled))}
	default:
		return nil
	}
}

func notAuthenticated() soap.HasFault {
	return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.NotAuthenticated))}
}

// closedChannel is the simulator's close signal, held by the default
// collector New registered. Every session's collector finds it there.
func closedChannel(ctx *simulator.Context) <-chan struct{} {
	si, ok := ctx.Map.Get(vim25.ServiceInstance).(*simulator.ServiceInstance)
	if !ok {
		return nil
	}
	if root, ok := ctx.Map.Get(si.Content.PropertyCollector).(*propertyCollector); ok {
		return root.closed
	}
	return nil
}

func sessionActive(ctx *simulator.Context) bool {
	if ctx.Session == nil {
		return true
	}
	response := ctx.Map.SessionManager().SessionIsActive(ctx, &types.SessionIsActive{SessionID: ctx.Session.Key, UserName: ctx.Session.UserName})
	body, ok := response.(*methods.SessionIsActiveBody)
	return !ok || body.Res == nil || body.Res.Returnval
}

func shapeUpdates(ctx *simulator.Context, update *types.UpdateSet) {
	if update == nil {
		return
	}
	var objects []types.ObjectContent
	for _, filter := range update.FilterSet {
		for _, obj := range filter.ObjectSet {
			shaped := types.ObjectContent{Obj: obj.Obj}
			for _, change := range obj.ChangeSet {
				shaped.PropSet = append(shaped.PropSet, types.DynamicProperty{Name: change.Name, Val: change.Val})
			}
			objects = append(objects, shaped)
		}
	}
	shapeProperties(ctx, objects)
	index := 0
	for i := range update.FilterSet {
		for j := range update.FilterSet[i].ObjectSet {
			obj := &update.FilterSet[i].ObjectSet[j]
			for k := range obj.ChangeSet {
				for _, prop := range objects[index].PropSet {
					if prop.Name == obj.ChangeSet[k].Name {
						obj.ChangeSet[k].Val = prop.Val
						break
					}
				}
			}
			index++
		}
	}
}

// filterWakeHook, set only by tests, runs after a parked wait chose a
// filter wake and before it takes the snapshot again.
var filterWakeHook atomic.Pointer[func()]
