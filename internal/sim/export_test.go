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

// HandlerCount is the number of update listeners in vcsim's registry.
func HandlerCount(s *Simulator) int {
	reg := reflect.ValueOf(s.model.Service.Context.Map).Elem()
	lock := (*sync.Mutex)(unsafe.Pointer(reg.FieldByName("m").UnsafeAddr()))
	lock.Lock()
	defer lock.Unlock()
	return reg.FieldByName("handlers").Len()
}
