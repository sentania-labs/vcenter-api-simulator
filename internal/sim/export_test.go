package sim

import (
	"io"
	"reflect"
	"sync"
	"time"
	"unsafe"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"
)

// SetResyncHook runs f in an empty-version wait before it restarts the
// collector, and returns a func that removes it.
func SetResyncHook(f func()) func() {
	resyncHook.Store(&f)
	return func() { resyncHook.Store(nil) }
}

// AbandonedRetrieval starts a retrieval of spec, one object a page, on the
// default collector of a session of its own and never continues it. The
// func it returns counts the continuation tokens that collector holds.
func AbandonedRetrieval(s *Simulator, spec types.PropertyFilterSpec) func() int {
	reg := s.model.Service.Context.Map
	ctx := &simulator.Context{Map: reg, Session: &simulator.Session{Registry: simulator.NewRegistry(), Map: reg}}
	pc := ctx.Session.Get(reg.Get(types.ManagedObjectReference{Type: "ServiceInstance", Value: "ServiceInstance"}).(*simulator.ServiceInstance).Content.PropertyCollector).(*propertyCollector)
	pc.RetrievePropertiesEx(ctx, &types.RetrievePropertiesEx{This: pc.Self, SpecSet: []types.PropertyFilterSpec{spec}, Options: types.RetrieveOptions{MaxObjects: 1}})
	return pc.RetrieveTokens
}

// SetEmptyWaitCap shortens the cap on parked empty-version waits for a test
// and returns a func that restores it.
func SetEmptyWaitCap(d time.Duration) func() {
	old := emptyWaitCap.Swap(int64(d))
	return func() { emptyWaitCap.Store(old) }
}

// SetWaitCeiling shortens the ceiling on waits for changes for a test and
// returns a func that restores it.
func SetWaitCeiling(d time.Duration) func() {
	old := waitCeiling.Swap(int64(d))
	return func() { waitCeiling.Store(old) }
}

// SetFilterWakeHook runs f in a parked wait after it chose a filter wake and
// before it takes the snapshot again, and returns a func that removes it.
func SetFilterWakeHook(f func()) func() {
	filterWakeHook.Store(&f)
	return func() { filterWakeHook.Store(nil) }
}

// HandlerRegistered reports whether vcsim's registry holds an update
// listener for ref. vcsim keeps that table private; read it under its lock.
func HandlerRegistered(s *Simulator, ref types.ManagedObjectReference) bool {
	reg := reflect.ValueOf(s.model.Service.Context.Map).Elem()
	mu := reg.FieldByName("m")
	lock := (*sync.Mutex)(unsafe.Pointer(mu.UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	for _, k := range reg.FieldByName("handlers").MapKeys() {
		if k.FieldByName("Type").String() == ref.Type && k.FieldByName("Value").String() == ref.Value {
			return true
		}
	}
	return false
}

// SetAuthDiagOutput sends the storage refusal lines to w for a test and
// returns a func that restores stdout.
func SetAuthDiagOutput(w io.Writer) func() {
	authDiagMu.Lock()
	old := authDiagOut
	authDiagOut = w
	authDiagMu.Unlock()
	return func() {
		authDiagMu.Lock()
		authDiagOut = old
		authDiagMu.Unlock()
	}
}

// HandlerType is the Go type of vcsim's registry listener for ref, or ""
// when there is none.
func HandlerType(s *Simulator, ref types.ManagedObjectReference) string {
	reg := reflect.ValueOf(s.model.Service.Context.Map).Elem()
	lock := (*sync.Mutex)(unsafe.Pointer(reg.FieldByName("m").UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	handlers := reg.FieldByName("handlers")
	for _, k := range handlers.MapKeys() {
		if k.FieldByName("Type").String() == ref.Type && k.FieldByName("Value").String() == ref.Value {
			return handlers.MapIndex(k).Elem().Type().String()
		}
	}
	return ""
}

// InternalURL is the address of vcsim's own loopback listener.
func InternalURL(s *Simulator) string {
	return s.server.URL.Scheme + "://" + s.server.URL.Host
}

// Home is the instance's temporary directory: every datastore file vcsim
// writes belongs under it.
func Home(s *Simulator) string { return s.home }

// SetExtraConfigDirect sets a VM's extraConfig the way the simulator's own
// build does, without passing vcsim's dispatch.
func SetExtraConfigDirect(s *Simulator, vm types.ManagedObjectReference, key, value string) {
	ctx := s.model.Service.Context
	obj := ctx.Map.Get(vm).(*simulator.VirtualMachine)
	ctx.WithLock(obj, func() {
		obj.Config.ExtraConfig = append(obj.Config.ExtraConfig, &types.OptionValue{Key: key, Value: value})
	})
}

// DatastoreRoots is the directory each datastore's files resolve under.
func DatastoreRoots(s *Simulator) []string {
	ctx := s.model.Service.Context
	var roots []string
	for _, obj := range ctx.Map.All("Datastore") {
		if ds, ok := obj.(*simulator.Datastore); ok {
			roots = append(roots, simulator.DatastoreDir(ctx, ds))
		}
	}
	return roots
}

// HandlerCount is the number of update listeners in vcsim's registry.
func HandlerCount(s *Simulator) int {
	reg := reflect.ValueOf(s.model.Service.Context.Map).Elem()
	lock := (*sync.Mutex)(unsafe.Pointer(reg.FieldByName("m").UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	return reg.FieldByName("handlers").Len()
}

// AllReferences is every object in the vCenter's registry, tasks included.
func AllReferences(s *Simulator) []types.ManagedObjectReference {
	var out []types.ManagedObjectReference
	for _, o := range s.model.Service.Context.Map.AllReference("") {
		out = append(out, o.Reference())
	}
	return out
}

// HostConfig is the config object a host holds, not a copy of it.
func HostConfig(s *Simulator, host types.ManagedObjectReference) *types.HostConfigInfo {
	return s.model.Service.Context.Map.Get(host).(*simulator.HostSystem).Config
}

// VMDevices is the device list a VM holds, not a copy of it.
func VMDevices(s *Simulator, vm types.ManagedObjectReference) []types.BaseVirtualDevice {
	return s.model.Service.Context.Map.Get(vm).(*simulator.VirtualMachine).Config.Hardware.Device
}

// Locked runs f holding the lock of the object ref names, as the
// simulator's own writers do.
func Locked(s *Simulator, ref types.ManagedObjectReference, f func()) {
	ctx := s.model.Service.Context
	ctx.WithLock(ctx.Map.Get(ref), f)
}

// LockedRef runs f holding the lock vcsim keeps for ref, as a reader or a
// writer of that object does. Unlike Locked, ref need not be in the
// registry: a session's views are not.
func LockedRef(s *Simulator, ref types.ManagedObjectReference, f func()) {
	ctx := s.model.Service.Context
	ctx.Map.WithLock(ctx, ref, f)
}
