package sim_test

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
)

// missingRequired walks a decoded property value and records every field the
// schema requires (no omitempty in its json tag) that is a nil pointer or nil
// interface, and so is absent from the XML.
func missingRequired(v reflect.Value, path string, seen map[string]int, depth int) {
	if depth > 12 {
		return
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Ptr:
		if !v.IsNil() {
			missingRequired(v.Elem(), path, seen, depth+1)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			missingRequired(v.Index(i), path+"[]", seen, depth+1)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.Anonymous {
				missingRequired(v.Field(i), path, seen, depth+1)
				continue
			}
			js := f.Tag.Get("json")
			fv := v.Field(i)
			if js != "" && js != "-" && !strings.Contains(js, "omitempty") && (fv.Kind() == reflect.Ptr || fv.Kind() == reflect.Interface) && fv.IsNil() {
				seen[fmt.Sprintf("%s: %s.%s", path, t.Name(), f.Name)]++
				continue
			}
			missingRequired(fv, path+"."+f.Name, seen, depth+1)
		}
	}
}

// requiredGaps reads every property of every object of one type and lists the
// schema-required fields that are absent.
func requiredGaps(t *testing.T, e *env, typ string) (objects int, gaps []string) {
	t.Helper()
	ctx := context.Background()
	c := e.client
	cv, err := methods.CreateContainerView(ctx, c, &types.CreateContainerView{This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: c.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: typ, All: types.NewBool(true)}},
		ObjectSet: []types.ObjectSpec{{Obj: cv.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, o := range r.Returnval.Objects {
		for _, p := range o.PropSet {
			missingRequired(reflect.ValueOf(p.Val), typ+"."+p.Name, seen, 0)
		}
	}
	for k, n := range seen {
		gaps = append(gaps, fmt.Sprintf("%s (%d)", k, n))
	}
	sort.Strings(gaps)
	return len(r.Returnval.Objects), gaps
}

// The checker finds a required field that is not there.
func TestRequiredGapsCheckerSeesAMissingField(t *testing.T) {
	seen := map[string]int{}
	missingRequired(reflect.ValueOf(types.ArrayOfOptionDef{OptionDef: []types.OptionDef{{}}}), "x", seen, 0)
	if len(seen) != 1 {
		t.Errorf("found %v", seen)
	}
}

// No inventory object the simulator sends lacks a field the schema requires,
// the distributed switch included. (Hosts have their own check, the option definition test.)
func TestInventoryObjectsCarryTheirRequiredFields(t *testing.T) {
	e := start(t, "required")
	for _, typ := range []string{"Datastore", "DistributedVirtualPortgroup", "ResourcePool", "Network", "Folder", "Datacenter", "ClusterComputeResource", "VirtualMachine", "DistributedVirtualSwitch"} {
		n, gaps := requiredGaps(t, e, typ)
		if n == 0 {
			t.Errorf("no %s to check", typ)
		}
		if len(gaps) > 0 {
			t.Errorf("%s: required fields absent:\n%s", typ, strings.Join(gaps, "\n"))
		}
	}
}

// The switch's uplink names cover every uplink a host attaches, and the
// default port setting is the VMware one.
func TestSwitchConfigNamesTheHostUplinks(t *testing.T) {
	e := start(t, "switch-config")
	ctx := context.Background()
	c := e.client
	pc := c.ServiceContent.PropertyCollector
	read := func(typ string, obj types.ManagedObjectReference, path string) any {
		t.Helper()
		r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
			PropSet: []types.PropertySpec{{Type: typ, PathSet: []string{path}}}, ObjectSet: []types.ObjectSpec{{Obj: obj}},
		}}})
		if err != nil || len(r.Returnval.Objects) != 1 || len(r.Returnval.Objects[0].PropSet) != 1 {
			t.Fatalf("%s %s: %v", obj, path, err)
		}
		return r.Returnval.Objects[0].PropSet[0].Val
	}
	view, err := methods.CreateContainerView(ctx, c, &types.CreateContainerView{This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder, Recursive: true, Type: []string{"DistributedVirtualSwitch"}})
	if err != nil {
		t.Fatal(err)
	}
	dvs := read("ContainerView", view.Returnval, "view").(types.ArrayOfManagedObjectReference).ManagedObjectReference[0]
	cfg := read("DistributedVirtualSwitch", dvs, "config").(types.VMwareDVSConfigInfo)
	pol, ok := cfg.UplinkPortPolicy.(*types.DVSNameArrayUplinkPortPolicy)
	if !ok || len(pol.UplinkPortName) == 0 {
		t.Fatalf("uplink policy %#v", cfg.UplinkPortPolicy)
	}
	have := map[string]bool{}
	for _, n := range pol.UplinkPortName {
		have[n] = true
	}
	if _, ok := cfg.DefaultPortConfig.(*types.VMwareDVSPortSetting); !ok {
		t.Errorf("default port config %#v", cfg.DefaultPortConfig)
	}
	for _, h := range e.cl().Hosts {
		net := read("HostSystem", h, "config.network.proxySwitch").(types.ArrayOfHostProxySwitch)
		for _, ps := range net.HostProxySwitch {
			for _, kv := range ps.UplinkPort {
				if !have[kv.Value] {
					t.Errorf("host %s attaches %s, the switch names %v", h, kv.Value, pol.UplinkPortName)
				}
			}
		}
	}
}
