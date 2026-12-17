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

// SetEmptyWaitCap shortens the cap on parked empty-version waits for a test
// and returns a func that restores it.
func SetEmptyWaitCap(d time.Duration) func() {
	old := emptyWaitCap.Swap(int64(d))
	return func() { emptyWaitCap.Store(old) }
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
