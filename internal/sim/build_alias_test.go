package sim_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/simulator/esx"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// memory is every pointer, slice and map reachable from a value, by
// address, with a path to where it was first seen. Strings and times are
// immutable and are not followed; neither is anything of size zero, which
// every allocation shares.
type memory map[uintptr]string

func (m memory) walk(path string, v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		if v.Type().Elem().Size() > 0 {
			if _, seen := m[v.Pointer()]; seen {
				return
			}
			m[v.Pointer()] = path
		}
		m.walk(path, v.Elem())
	case reflect.Interface:
		if !v.IsNil() {
			m.walk(path, v.Elem())
		}
	case reflect.Slice:
		if v.Len() == 0 {
			return
		}
		if v.Type().Elem().Size() > 0 {
			m[v.Pointer()] = path
		}
		for i := 0; i < v.Len(); i++ {
			m.walk(fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			m.walk(fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		m[v.Pointer()] = path
		for it := v.MapRange(); it.Next(); {
			m.walk(fmt.Sprintf("%s[%v]", path, it.Key()), it.Value())
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				m.walk(path+"."+v.Type().Field(i).Name, v.Field(i))
			}
		}
	}
}

func memoryOf(v any) memory {
	m := memory{}
	m.walk("", reflect.ValueOf(v))
	return m
}

// TestBuiltObjectsShareNoMemory walks the config of every host of a build,
// and the devices every VM takes from vcsim's device template, and fails on
// any pointer, slice or map that two of them hold in common, or that one
// holds in common with the template it was copied from.
//
// A VM's disks are not walked: they are not copied from a template, and
// vcsim points the backing of every disk on a datastore at that datastore's
// own reference (virtual_machine.go, "info.Datastore = &ds.Self"), as it
// did before the copy changed.
func TestBuiltObjectsShareNoMemory(t *testing.T) {
	e := buildExample(t, "rightsizing")
	owner := map[uintptr]string{}
	for addr, path := range memoryOf(esx.HostSystem.Config) {
		owner[addr] = "the host config template" + path
	}
	for addr, path := range memoryOf(esx.AdvancedOptions) {
		owner[addr] = "the advanced option template" + path
	}
	for addr, path := range memoryOf(esx.VirtualDevice) {
		owner[addr] = "the device template" + path
	}
	shared := 0
	claim := func(who string, m memory) {
		if len(m) == 0 {
			t.Errorf("%s: nothing to walk", who)
		}
		for addr, path := range m {
			if other, taken := owner[addr]; taken {
				if shared++; shared <= 20 {
					t.Errorf("%s%s is the same memory as %s", who, path, other)
				}
				continue
			}
			owner[addr] = who + path
		}
	}
	templateKeys := map[int32]bool{}
	for _, d := range esx.VirtualDevice {
		templateKeys[d.GetVirtualDevice().Key] = true
	}
	hosts, vms := 0, 0
	for _, cl := range e.sim.Clusters {
		for _, h := range cl.Hosts {
			hosts++
			sim.Locked(e.sim, h, func() { claim(h.Value+" config", memoryOf(sim.HostConfig(e.sim, h))) })
		}
		for _, vm := range cl.VMs {
			vms++
			sim.Locked(e.sim, vm, func() {
				var fromTemplate []types.BaseVirtualDevice
				for _, d := range sim.VMDevices(e.sim, vm) {
					if templateKeys[d.GetVirtualDevice().Key] {
						fromTemplate = append(fromTemplate, d)
					}
				}
				if len(fromTemplate) != len(templateKeys) {
					t.Errorf("%s has %d of the template's %d devices", vm.Value, len(fromTemplate), len(templateKeys))
				}
				for i, d := range fromTemplate {
					claim(fmt.Sprintf("%s device %d", vm.Value, i), memoryOf(d))
				}
			})
		}
	}
	if hosts < 8 || vms < 48 {
		t.Fatalf("walked %d hosts and %d VMs", hosts, vms)
	}
	if shared > 20 {
		t.Errorf("and %d more", shared-20)
	}
}

// scribble changes, in place, every string, number and flag reachable from
// v through pointers, slices and interfaces, and counts them.
func scribble(v reflect.Value) int {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return 0
		}
		return scribble(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			return 0
		}
		if e := v.Elem(); e.Kind() == reflect.Pointer {
			return scribble(e)
		} else if v.CanSet() {
			// a value held directly: scribble on a copy and put it back
			n := reflect.New(e.Type()).Elem()
			n.Set(e)
			changed := scribble(n)
			v.Set(n)
			return changed
		}
		return 0
	case reflect.Slice, reflect.Array:
		changed := 0
		for i := 0; i < v.Len(); i++ {
			changed += scribble(v.Index(i))
		}
		return changed
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			return 0
		}
		changed := 0
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				changed += scribble(v.Field(i))
			}
		}
		return changed
	}
	if !v.CanSet() {
		return 0
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(v.String() + "~")
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(v.Float() + 1)
	default:
		return 0
	}
	return 1
}

// TestChangingOneObjectChangesNoOther changes every nested value of one
// host's config and of the devices one VM took from the device template,
// in the objects the vCenter holds, and reads every property of every
// object before and after: nothing but that host, the managers that
// publish that host's config, and that VM reads differently.
func TestChangingOneObjectChangesNoOther(t *testing.T) {
	since := time.Now().Add(-time.Minute)
	e := buildExample(t, "rightsizing")
	digests := func() map[string]string {
		out := map[string]string{}
		for _, o := range readAll(t, e, since) {
			for _, n := range o.names() {
				out[o.key()+" "+n] = o.props[n]
			}
		}
		return out
	}
	host, vm := e.sim.Clusters[0].Hosts[1], e.sim.Clusters[1].VMs[2]
	var managers mo.HostSystem
	if err := property.DefaultCollector(e.client).RetrieveOne(context.Background(), host, []string{"configManager"}, &managers); err != nil {
		t.Fatal(err)
	}
	may := map[string]bool{"HostSystem:" + host.Value: true, "VirtualMachine:" + vm.Value: true}
	cm := reflect.ValueOf(managers.ConfigManager)
	for i := 0; i < cm.NumField(); i++ {
		if ref, ok := cm.Field(i).Interface().(*types.ManagedObjectReference); ok && ref != nil {
			may[ref.Type+":"+ref.Value] = true
		}
	}
	templateKeys := map[int32]bool{}
	for _, d := range esx.VirtualDevice {
		templateKeys[d.GetVirtualDevice().Key] = true
	}

	// what reads differently from one read to the next anyway (the session's
	// own record of its last call) says nothing about the change
	first, before := digests(), digests()
	sim.Locked(e.sim, host, func() {
		if n := scribble(reflect.ValueOf(sim.HostConfig(e.sim, host))); n < 1000 {
			t.Errorf("changed only %d values of the host's config", n)
		}
	})
	sim.Locked(e.sim, vm, func() {
		n := 0
		for _, d := range sim.VMDevices(e.sim, vm) {
			if templateKeys[d.GetVirtualDevice().Key] {
				n += scribble(reflect.ValueOf(d))
			}
		}
		if n < 50 {
			t.Errorf("changed only %d values of the VM's devices", n)
		}
	})
	after := digests()

	if len(after) != len(before) {
		t.Fatalf("%d properties before, %d after", len(before), len(after))
	}
	changed := map[string]bool{}
	for key, value := range before {
		object := strings.SplitN(key, " ", 2)[0]
		if first[key] != value {
			if may[object] || !strings.HasPrefix(object, "SessionManager:") {
				t.Errorf("%s reads differently from one read to the next", key)
			}
			continue
		}
		if after[key] != value {
			changed[object] = true
			if !may[object] {
				t.Errorf("%s reads differently after another object was changed", key)
			}
		}
	}
	for _, key := range []string{"HostSystem:" + host.Value, "VirtualMachine:" + vm.Value} {
		if !changed[key] {
			t.Errorf("%s reads the same after it was changed", key)
		}
	}
	t.Logf("%d objects read differently, of %d properties read: %v", len(changed), len(before), changed)
}
