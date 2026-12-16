package sim

import (
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/vmware/govmomi/simulator"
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
	// empty holds the empty-version waits now blocked on this collector.
	emptyMu sync.Mutex
	empty   map[*emptyWait]struct{}
}

// emptyWait is an empty-version wait whose snapshot held nothing. It ends
// early when the client cancels or creates a filter on the collector.
type emptyWait struct {
	cancel chan struct{}
	filter chan struct{}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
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
	p.emptyMu.Lock()
	for w := range p.empty {
		signal(w.cancel)
	}
	p.emptyMu.Unlock()
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate().CancelWaitForUpdates(req)
}

func (p *propertyCollector) CreateFilter(ctx *simulator.Context, req *types.CreateFilter) soap.HasFault {
	p.stateMu.Lock()
	response := p.delegate().CreateFilter(ctx, req)
	p.stateMu.Unlock()
	if response.Fault() == nil {
		p.emptyMu.Lock()
		for w := range p.empty {
			signal(w.filter)
		}
		p.emptyMu.Unlock()
	}
	return response
}

func (p *propertyCollector) DestroyPropertyCollector(ctx *simulator.Context, req *types.DestroyPropertyCollector) soap.HasFault {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate().DestroyPropertyCollector(ctx, req)
}

func (p *propertyCollector) ContinueRetrievePropertiesEx(ctx *simulator.Context, req *types.ContinueRetrievePropertiesEx) soap.HasFault {
	response := p.PropertyCollector.ContinueRetrievePropertiesEx(ctx, req)
	if body, ok := response.(*methods.ContinueRetrievePropertiesExBody); ok && body.Res != nil {
		shapeProperties(ctx, body.Res.Returnval.Objects)
	}
	return response
}
func (p *propertyCollector) RetrievePropertiesEx(ctx *simulator.Context, req *types.RetrievePropertiesEx) soap.HasFault {
	response := p.PropertyCollector.RetrievePropertiesEx(ctx, req)
	if body, ok := response.(*methods.RetrievePropertiesExBody); ok && body.Res != nil && body.Res.Returnval != nil {
		shapeProperties(ctx, body.Res.Returnval.Objects)
	}
	return response
}
func (p *propertyCollector) RetrieveProperties(ctx *simulator.Context, req *types.RetrieveProperties) soap.HasFault {
	response := p.PropertyCollector.RetrieveProperties(ctx, req)
	if body, ok := response.(*methods.RetrievePropertiesBody); ok && body.Res != nil {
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
func shapeProperties(ctx *simulator.Context, objects []types.ObjectContent) {
	var state *performanceState
	var frame map[perfRef]workload
	var perf *storagePerformance
	for _, obj := range objects {
		if obj.Obj.Type != "HostSystem" && obj.Obj.Type != "VirtualMachine" && obj.Obj.Type != "ClusterComputeResource" {
			continue
		}
		for _, prop := range obj.PropSet {
			if prop.Name == "summary" || strings.HasPrefix(prop.Name, "summary.quickStats") || strings.HasPrefix(prop.Name, "summary.usageSummary") {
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
		// WaitForUpdates has no empty answer: it only ends without
		// updates when the wait is cut off.
		result.Fault_ = simulator.Fault("", new(types.RequestCanceled))
	}
	return result
}

func (p *propertyCollector) WaitForUpdatesEx(ctx *simulator.Context, req *types.WaitForUpdatesEx) soap.HasFault {
	if req.Version != "" {
		p.stateMu.RLock()
		delegate := p.delegate()
		p.stateMu.RUnlock()
		return shapeResponse(ctx, delegate.WaitForUpdatesEx(ctx, req))
	}
	// A resync must not queue behind an orphaned incremental long poll, so
	// it cancels the old wait first. It registers before taking the
	// snapshot, so a filter created meanwhile is not missed.
	p.waitMu.Lock()
	p.CancelWaitForUpdates(&types.CancelWaitForUpdates{This: req.This})
	w := &emptyWait{cancel: make(chan struct{}, 1), filter: make(chan struct{}, 1)}
	p.emptyMu.Lock()
	if p.empty == nil {
		p.empty = map[*emptyWait]struct{}{}
	}
	p.empty[w] = struct{}{}
	p.emptyMu.Unlock()
	p.waitMu.Unlock()
	defer func() {
		p.emptyMu.Lock()
		delete(p.empty, w)
		p.emptyMu.Unlock()
	}()
	response := p.snapshot(ctx, req)
	if !emptySnapshot(response) {
		return response
	}
	return p.waitEmpty(ctx, req, w, response.(*methods.WaitForUpdatesExBody).Res.Returnval.Version)
}

// snapshot restarts the collector's filters and collects their full state,
// without blocking.
func (p *propertyCollector) snapshot(ctx *simulator.Context, req *types.WaitForUpdatesEx) soap.HasFault {
	p.waitMu.Lock()
	p.restartSnapshot(ctx)
	p.stateMu.RLock()
	delegate := p.delegate()
	p.stateMu.RUnlock()
	p.waitMu.Unlock()
	return shapeResponse(ctx, delegate.WaitForUpdatesEx(ctx, req))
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

// emptyWaitPoll is how often a blocked empty-version wait looks for objects
// entering its filters and for its session ending.
const emptyWaitPoll = 50 * time.Millisecond

// waitEmpty blocks an empty-version wait whose snapshot held nothing, as a
// real vCenter does: up to maxWaitSeconds (none: no limit, as vcsim's
// incremental wait), then a response without returnval. vcsim instead
// answered at once with a bare version, which VMware's Java client re-asks
// in a tight loop. It answers early with the update when an object enters a
// filter or a filter is created, with RequestCanceled on
// CancelWaitForUpdates, with NotAuthenticated when the session ends, and
// without returnval when the client goes away or the simulator closes.
func (p *propertyCollector) waitEmpty(ctx *simulator.Context, req *types.WaitForUpdatesEx, w *emptyWait, version string) soap.HasFault {
	empty := &methods.WaitForUpdatesExBody{Res: &types.WaitForUpdatesExResponse{}}
	var timeout <-chan time.Time
	if req.Options != nil && req.Options.MaxWaitSeconds != nil {
		switch max := *req.Options.MaxWaitSeconds; {
		case max == 0:
			return empty
		case max > 0:
			timer := time.NewTimer(time.Duration(max) * time.Second)
			defer timer.Stop()
			timeout = timer.C
		}
	}
	var gone, closed <-chan struct{}
	if hub := hubFor(ctx.Map); hub != nil {
		closed = hub.closed
		if ctx.Session != nil {
			gone = hub.requestDone(ctx.Session.Key, req.This.Value)
		}
	}
	poll := time.NewTicker(emptyWaitPoll)
	defer poll.Stop()
	var maxObjects int32
	if req.Options != nil {
		maxObjects = req.Options.MaxObjectUpdates
	}
	for {
		select {
		case <-timeout:
			return empty
		case <-gone:
			return empty
		case <-closed:
			return empty
		case <-w.cancel:
			return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.RequestCanceled))}
		case <-w.filter:
			response := p.snapshot(ctx, req)
			if !emptySnapshot(response) {
				return response
			}
			version = response.(*methods.WaitForUpdatesExBody).Res.Returnval.Version
		case <-poll.C:
			if !sessionActive(ctx) {
				return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.NotAuthenticated))}
			}
			// One non-blocking incremental pass: objects that entered a
			// filter since the snapshot.
			p.stateMu.RLock()
			delegate := p.delegate()
			p.stateMu.RUnlock()
			response := shapeResponse(ctx, delegate.WaitForUpdatesEx(ctx, &types.WaitForUpdatesEx{This: req.This, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0), MaxObjectUpdates: maxObjects}}))
			if body := response.(*methods.WaitForUpdatesExBody); body.Fault_ != nil || (body.Res != nil && body.Res.Returnval != nil) {
				return response
			}
		}
	}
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
