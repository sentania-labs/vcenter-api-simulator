package sim

import (
	"context"
	"reflect"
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
	// versions numbers the update sets clients see.
	versions versionState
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
	filters := p.delegate().Filters()
	p.delegate().Unlisten(ctx)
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
		addFilterListener(ctx, fresh)
		p.active.RenameFilter(freshRef, ref)
	}
}

func (p *propertyCollector) delegate() *simulator.PropertyCollector {
	if p.active != nil {
		return p.active
	}
	return &p.PropertyCollector
}

// Property reads see the live delegate's filter list, including filters
// destroyed directly through their stable references, as a copy: the read
// goes on after this returns, while filters are created and destroyed.
func (p *propertyCollector) Get() mo.Reference {
	p.stateMu.RLock()
	defer p.stateMu.RUnlock()
	return p.delegate().Get()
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
	if body, ok := response.(*methods.CreateFilterBody); ok && body.Res != nil {
		if f, ok := ctx.Session.Get(body.Res.Returnval).(*simulator.PropertyFilter); ok {
			addFilterListener(ctx, f)
		}
	}
	p.stateMu.Unlock()
	if response.Fault() == nil {
		p.wake(&p.filtered)
	}
	return response
}

// listViewFilter is the registry listener of a filter that traverses a
// ListView. vcsim's own listener makes the filter forget every object it
// has sent whenever a traversal root changes, so each ModifyListView
// re-entered the whole view; a real vCenter enters only the added objects.
// This listener stays silent only when a ListView root gained members and
// lost none: the collector still sees the view change and enters what is
// new. Every other change (members removed, or a root that is not a view)
// goes to vcsim's listener, which re-enters the filter's objects as before.
type listViewFilter struct {
	*simulator.PropertyFilter

	mu      sync.Mutex
	members map[types.ManagedObjectReference]map[types.ManagedObjectReference]bool
}

func (l *listViewFilter) UpdateObject(ctx *simulator.Context, o mo.Reference, changes []types.PropertyChange) {
	if view, ok := o.(*mo.ListView); ok && l.grew(view) {
		return
	}
	l.PropertyFilter.UpdateObject(ctx, o, changes)
}

// grew records view's members if it is one of the filter's ListView roots
// and reports whether every member it had before is still there.
func (l *listViewFilter) grew(view *mo.ListView) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	old, ok := l.members[view.Self]
	if !ok {
		return false
	}
	now := memberSet(view.View)
	l.members[view.Self] = now
	for ref := range old {
		if !now[ref] {
			return false
		}
	}
	return true
}

func memberSet(refs []types.ManagedObjectReference) map[types.ManagedObjectReference]bool {
	set := make(map[types.ManagedObjectReference]bool, len(refs))
	for _, ref := range refs {
		set[ref] = true
	}
	return set
}

// addFilterListener registers f's listener: vcsim's own, or listViewFilter
// for a filter that traverses a ListView, which starts from the views'
// current members. The registry keys listeners by reference, so this
// replaces any earlier one and DestroyPropertyFilter still removes it.
func addFilterListener(ctx *simulator.Context, f *simulator.PropertyFilter) {
	var l *listViewFilter
	for _, set := range f.Spec.ObjectSet {
		if set.Obj.Type != "ListView" || len(set.SelectSet) == 0 {
			continue
		}
		view, ok := ctx.Session.Get(set.Obj).(*simulator.ListView)
		if !ok {
			continue
		}
		if l == nil {
			l = &listViewFilter{PropertyFilter: f, members: map[types.ManagedObjectReference]map[types.ManagedObjectReference]bool{}}
		}
		ctx.WithLock(view, func() { l.members[set.Obj] = memberSet(view.View) })
	}
	// Neither is registered for a session that has ended.
	if l == nil {
		ctx.AddSessionHandler(f)
		return
	}
	ctx.AddSessionHandler(l)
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
		// WaitForUpdates has no empty answer. A parked wait that runs out
		// its cap answers a bare version: the one sent, else the current.
		version := req.Version
		if version == "" {
			version = p.versions.current()
		}
		result.Res = &types.WaitForUpdatesResponse{Returnval: types.UpdateSet{Version: version}}
	}
	return result
}

// WaitForUpdatesEx numbers what the client sees as vCenter does (capture
// in #58). vcsim only tells an empty version from any other and answers
// '-' and then 'P' on every page; versionState translates both ways.
//
// A page version (one with "_") is single use, as the API has it: the last
// page delivered can be continued by one call, and a page of the latest
// paged set that was continued already, or that another call is
// continuing, is InvalidCollectorVersion. vcsim hands its pending page to
// whichever call arrives first, so the caller following its versions would
// miss the page another call took. A page version this collector did not
// issue is treated as current, as before.
func (p *propertyCollector) WaitForUpdatesEx(ctx *simulator.Context, req *types.WaitForUpdatesEx) soap.HasFault {
	claimed, stale := p.versions.claim(req.Version)
	if stale {
		return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.InvalidCollectorVersion))}
	}
	inner := *req
	if inner.Version != "" {
		inner.Version = "-"
	}
	response := p.waitForUpdatesEx(ctx, &inner)
	if body, ok := response.(*methods.WaitForUpdatesExBody); ok && body.Fault_ == nil && body.Res != nil && body.Res.Returnval != nil {
		set := body.Res.Returnval
		set.Version = p.versions.next(req.Version == "", set.Truncated != nil && *set.Truncated)
	} else if claimed {
		p.versions.unclaim() // no page delivered: the version can be sent again
	}
	return response
}

func (p *propertyCollector) waitForUpdatesEx(ctx *simulator.Context, req *types.WaitForUpdatesEx) soap.HasFault {
	var wake wakeups
	if req.Version == "" {
		if hook := resyncHook.Load(); hook != nil {
			(*hook)()
		}
		// A resync must not queue behind an orphaned incremental long poll.
		// Serialize delegate replacement and the snapshot, and cancel the
		// old delegate's waits; an incremental wait runs without this lock.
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
	if req.Version != "" {
		waitCtx, stop := untilClosed(ctx)
		defer stop()
		return shapeResponse(ctx, delegate.WaitForUpdatesEx(waitCtx, withCeiling(req)))
	}
	// The snapshot does not block. It is taken before another first wait
	// can restart the collector, so that each first wait collects, and
	// listens with, the filters it made.
	response := func() soap.HasFault {
		defer p.waitMu.Unlock()
		return delegate.WaitForUpdatesEx(ctx, withCeiling(req))
	}()
	if shapeResponse(ctx, response); emptySnapshot(response) {
		return p.park(ctx, req, wake)
	}
	return response
}

// withCeiling is req with maxWaitSeconds no longer than waitCeiling, so that
// no request is held for as long as a client cares to ask. Running out
// answers without returnval, which a client that named no maxWaitSeconds
// must expect as well: the server may answer early.
func withCeiling(req *types.WaitForUpdatesEx) *types.WaitForUpdatesEx {
	ceiling := int32(time.Duration(waitCeiling.Load()) / time.Second)
	var options types.WaitOptions
	if req.Options != nil {
		options = *req.Options
	}
	// a negative wait is one without a limit to vcsim
	if max := options.MaxWaitSeconds; max != nil && *max >= 0 && *max <= ceiling {
		return req
	}
	capped := *req
	options.MaxWaitSeconds = &ceiling
	capped.Options = &options
	return &capped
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

// waitCeiling bounds a wait for changes, whatever maxWaitSeconds asks for.
var waitCeiling atomic.Int64

func init() { waitCeiling.Store(int64(15 * time.Minute)) }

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
				return sessionClosed()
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
				return sessionClosed()
			}
			// The same steps as a first wait, without cancelling this one.
			// A destroy or cancel that came meanwhile wins: a destroy
			// before the snapshot, a cancel after it as well.
			response, fault := func() (soap.HasFault, soap.HasFault) {
				p.waitMu.Lock()
				defer p.waitMu.Unlock()
				if fault := p.wakeOutcome(req, wake); fault != nil {
					return nil, fault
				}
				wake.filtered = p.wakeups().filtered
				p.restartSnapshot(ctx)
				p.stateMu.RLock()
				delegate := p.delegate()
				p.stateMu.RUnlock()
				response := delegate.WaitForUpdatesEx(ctx, req)
				return response, p.wakeOutcome(req, wake)
			}()
			if fault != nil {
				return fault
			}
			if shapeResponse(ctx, response); !emptySnapshot(response) {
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

// sessionClosed answers a wait whose session ended after the call was
// received: RequestCanceled, as the API documents it.
func sessionClosed() soap.HasFault {
	return &methods.WaitForUpdatesExBody{Fault_: simulator.Fault("", new(types.RequestCanceled))}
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

// untilClosed returns ctx with a context that also ends when the simulator
// closes, for vcsim's wait, which ends with its context and answers without
// an update. Call stop when the wait has answered.
func untilClosed(ctx *simulator.Context) (*simulator.Context, func()) {
	closed := closedChannel(ctx)
	if closed == nil {
		return ctx, func() {}
	}
	parent := ctx.Context
	if parent == nil {
		parent = context.Background()
	}
	ending, stop := context.WithCancel(parent)
	go func() {
		select {
		case <-closed:
			stop()
		case <-ending.Done():
		}
	}()
	clone := *ctx
	clone.Context = ending
	return &clone, stop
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

// resyncHook, set only by tests, runs in an empty-version wait before it
// restarts the collector.
var resyncHook atomic.Pointer[func()]

// versionState numbers the update sets one collector delivers, as vCenter
// does: the truncated pages of a set started with an empty version carry
// 0_1, 0_2, ...; the pages of a later set carry <version>_1, ... (not
// captured; the same form); a completed set carries an integer that rises
// by one per delivered set, except that a resync ends at the current one.
// A version the collector did not issue gets what it got before: vcsim
// treats any non-empty version as current. The state lives in the
// collector, so it goes with the collector and its session.
type versionState struct {
	mu    sync.Mutex
	n     int    // the last completed set's version
	first bool   // the open set began with an empty version
	base  string // the open set's page prefix
	pages int    // pages of the open set delivered; 0: no open set
	// claimed is set while a call continues the last page delivered.
	claimed bool
	// The latest set delivered in pages: its prefix and how many pages.
	pagedBase string
	paged     int
}

// claim looks at the version a wait sent. The last page delivered, which
// no other call is continuing, is claimed for this call; a page of the
// latest paged set that was continued, or is being continued, is stale.
// Any other version is neither.
func (v *versionState) claim(version string) (claimed, stale bool) {
	base, n, ok := strings.Cut(version, "_")
	if !ok {
		return false, false
	}
	page, err := strconv.Atoi(n)
	if err != nil {
		return false, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pages > 0 && base == v.base && page == v.pages && !v.claimed {
		v.claimed = true
		return true, false
	}
	if v.paged > 0 && base == v.pagedBase && page >= 1 && page <= v.paged {
		return false, true
	}
	return false, false
}

// unclaim lets the last page delivered be continued again, after a call
// that claimed it delivered nothing.
func (v *versionState) unclaim() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.claimed = false
}

// next returns the version of a delivered set and records it. first is a
// set the client asked for with an empty version.
func (v *versionState) next(first, truncated bool) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.claimed = false // a delivered set ends any continuation
	if first {
		v.pages = 0 // an empty version restarts the snapshot
	}
	if v.pages == 0 {
		v.first = first
		v.base = strconv.Itoa(v.n)
		if first {
			v.base = "0"
		}
	}
	if truncated {
		v.pages++
		v.pagedBase, v.paged = v.base, v.pages
		return v.base + "_" + strconv.Itoa(v.pages)
	}
	v.pages = 0
	if !v.first || v.n == 0 {
		v.n++
	}
	return strconv.Itoa(v.n)
}

func (v *versionState) current() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strconv.Itoa(v.n)
}
