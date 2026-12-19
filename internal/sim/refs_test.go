package sim_test

import (
	"encoding/xml"
	"fmt"
	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"

	"context"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
)

// retrieveAll reads every property of one object the way an all=true filter
// does and returns the raw answer.
func (e *env) retrieveAll(typ, id string) []byte {
	e.t.Helper()
	_, b := e.post("/sdk", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><RetrievePropertiesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><specSet><propSet><type>%s</type><all>true</all></propSet><objectSet><obj type="%s">%s</obj></objectSet></specSet><options></options></RetrievePropertiesEx></soapenv:Body></soapenv:Envelope>`, typ, typ, id))
	return b
}

// exists reports whether an object answers an all-properties read. Only
// ManagedObjectNotFound means there is no such object; any other fault, a
// non-200 answer without it, or an answer that does not hold the object stops
// the test, so a broken session cannot pass for "exists".
func (e *env) exists(typ, id string) bool {
	e.t.Helper()
	b := e.retrieveAll(typ, id)
	s := string(b)
	switch {
	case strings.Contains(s, "ManagedObjectNotFound"):
		return false
	case strings.Contains(s, "Fault>") || !strings.Contains(s, "RetrievePropertiesExResponse"):
		e.t.Fatalf("read of %s %s: %.300s", typ, id, s)
	case !strings.Contains(s, ">"+id+"</obj>"):
		e.t.Fatalf("read of %s %s answered without the object: %.300s", typ, id, s)
	}
	return true
}

// objectRefs lists every managed object reference in an all=true answer:
// each element that carries a plain type attribute, with the property it was
// found under. The object itself is not a reference.
func objectRefs(t *testing.T, doc []byte) []refSite {
	t.Helper()
	if !strings.Contains(string(doc), "RetrievePropertiesExResponse") {
		t.Fatalf("not a RetrievePropertiesEx answer: %.300s", doc)
	}
	d := xml.NewDecoder(strings.NewReader(string(doc)))
	var out []refSite
	var path []string
	var prop string
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("answer is not well-formed XML: %v", err)
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			path = append(path, tk.Name.Local)
			var typ string
			var has bool
			for _, a := range tk.Attr {
				if a.Name.Space == "" && a.Name.Local == "type" {
					typ, has = a.Value, true
				}
			}
			if tk.Name.Local == "name" && len(path) >= 2 && path[len(path)-2] == "propSet" {
				var s string
				if d.DecodeElement(&s, &tk) == nil {
					prop = s
				}
				path = path[:len(path)-1]
				continue
			}
			if !has || (tk.Name.Local == "obj" && len(path) >= 2 && path[len(path)-2] == "objects") {
				continue
			}
			var id string
			if err := d.DecodeElement(&id, &tk); err != nil {
				t.Fatalf("answer is not well-formed XML: %v", err)
			}
			path = path[:len(path)-1]
			out = append(out, refSite{prop: prop, elem: tk.Name.Local, typ: typ, id: strings.TrimSpace(id)})
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
}

type refSite struct{ prop, elem, typ, id string }

// Every reference an inventory object sends in an all=true read has a type and
// a value and names an object the simulator has.
func TestInventoryReferencesPointAtRealObjects(t *testing.T) {
	e := start(t, "refs")
	ctx := context.Background()
	pc := e.client.ServiceContent.PropertyCollector
	cv, err := methods.CreateContainerView(ctx, e.client, &types.CreateContainerView{This: *e.client.ServiceContent.ViewManager, Container: e.client.ServiceContent.RootFolder, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: "ManagedEntity", PathSet: []string{"name"}}},
		ObjectSet: []types.ObjectSpec{{Obj: cv.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	// every inventory object (the topology is small), the root folder and
	// every task the task manager remembers
	var objs []types.ManagedObjectReference
	seenType := map[string]bool{}
	for _, o := range res.Returnval.Objects {
		objs = append(objs, o.Obj)
		seenType[o.Obj.Type] = true
	}
	for _, want := range []string{"ClusterComputeResource", "HostSystem", "Datastore", "Folder", "ResourcePool", "Datacenter", "Network", "DistributedVirtualPortgroup", "VirtualMachine"} {
		if !seenType[want] {
			t.Errorf("the topology has no %s to check", want)
		}
	}
	objs = append(objs, e.client.ServiceContent.RootFolder)
	// the build keeps none of its own tasks: a tool's call makes one to check
	off, err := object.NewVirtualMachine(e.client, e.cl().VMs[0]).PowerOff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := off.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	inventory := len(objs)
	tasks, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: "TaskManager", PathSet: []string{"recentTask"}}},
		ObjectSet: []types.ObjectSpec{{Obj: *e.client.ServiceContent.TaskManager}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range tasks.Returnval.Objects {
		for _, p := range o.PropSet {
			if a, ok := p.Val.(types.ArrayOfManagedObjectReference); ok {
				objs = append(objs, a.ManagedObjectReference...)
			}
		}
	}
	if len(objs) == inventory {
		t.Fatal("the task manager remembers no task to check")
	}
	if len(objs) < 29 {
		t.Fatalf("only %d objects to check", len(objs))
	}
	offenders := map[string]int{}
	alive := map[[2]string]bool{}
	for _, o := range objs {
		for _, r := range objectRefs(t, e.retrieveAll(o.Type, o.Value)) {
			key := fmt.Sprintf("%s.%s -> %s %q", o.Type, r.prop, r.typ, r.id)
			switch {
			case r.typ == "":
				offenders[key+" (empty type)"]++
			case r.id == "":
				offenders[key+" (empty value)"]++
			default:
				k := [2]string{r.typ, r.id}
				ok, known := alive[k]
				if !known {
					ok = e.exists(r.typ, r.id)
					alive[k] = ok
				}
				if !ok {
					offenders[key+" (no such object)"]++
				}
			}
		}
	}
	var list []string
	for k := range offenders {
		list = append(list, k)
	}
	sort.Strings(list)
	if len(list) > 0 {
		t.Errorf("%d references do not point at a real object:\n%s", len(list), strings.Join(list, "\n"))
	}
}

// The browsers and the root pool answer for the objects they belong to.
func TestInventoryReferenceTargets(t *testing.T) {
	e := start(t, "refs-targets")
	ctx := context.Background()
	c := e.client
	pc := c.ServiceContent.PropertyCollector
	get := func(obj types.ManagedObjectReference, path string) any {
		t.Helper()
		r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
			PropSet: []types.PropertySpec{{Type: obj.Type, PathSet: []string{path}}}, ObjectSet: []types.ObjectSpec{{Obj: obj}},
		}}})
		if err != nil || len(r.Returnval.Objects) != 1 || len(r.Returnval.Objects[0].PropSet) != 1 {
			t.Fatalf("%s %s: %v", obj, path, err)
		}
		return r.Returnval.Objects[0].PropSet[0].Val
	}
	host := e.cl().Hosts[0]
	hostDS := get(host, "datastore").(types.ArrayOfManagedObjectReference).ManagedObjectReference
	hb := get(host, "datastoreBrowser").(types.ManagedObjectReference)
	if hb.Type != "HostDatastoreBrowser" || hb.Value != "datastoreBrowser-"+host.Value {
		t.Errorf("host browser %v", hb)
	}
	if got := get(hb, "datastore").(types.ArrayOfManagedObjectReference).ManagedObjectReference; !reflect.DeepEqual(got, hostDS) {
		t.Errorf("host browser lists %v, the host has %v", got, hostDS)
	}
	for _, ds := range hostDS {
		b := get(ds, "browser").(types.ManagedObjectReference)
		if b.Type != "HostDatastoreBrowser" || b.Value != "datastoreBrowser-"+ds.Value {
			t.Errorf("datastore %s browser %v", ds, b)
		}
		if got := get(b, "datastore").(types.ArrayOfManagedObjectReference).ManagedObjectReference; !reflect.DeepEqual(got, []types.ManagedObjectReference{ds}) {
			t.Errorf("browser of %s lists %v", ds, got)
		}
	}
	pool := get(e.cl().Ref, "resourcePool").(types.ManagedObjectReference)
	if cfg := get(pool, "config").(types.ResourceConfigSpec); cfg.Entity == nil || *cfg.Entity != pool {
		t.Errorf("root pool config.entity %v, want %v", cfg.Entity, pool)
	}
	if sum := get(pool, "summary").(types.ResourcePoolSummary); sum.Config.Entity == nil || *sum.Config.Entity != pool {
		t.Errorf("root pool summary.config.entity %v, want %v", sum.Config.Entity, pool)
	}
	if cache := get(host, "config.cacheConfigurationInfo"); cache != nil {
		if a, ok := cache.(types.ArrayOfHostCacheConfigurationInfo); ok && len(a.HostCacheConfigurationInfo) > 0 {
			t.Errorf("host cache entries %v", a.HostCacheConfigurationInfo)
		}
	}
}

// poolSelf reads the references a cluster's root pool gives for itself.
func poolSelf(t *testing.T, e *env, cluster types.ManagedObjectReference) (pool types.ManagedObjectReference, config, summary *types.ManagedObjectReference) {
	t.Helper()
	ctx := context.Background()
	read := func(obj types.ManagedObjectReference, path string) any {
		r, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{This: e.client.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{{
			PropSet: []types.PropertySpec{{Type: obj.Type, PathSet: []string{path}}}, ObjectSet: []types.ObjectSpec{{Obj: obj}},
		}}})
		if err != nil || len(r.Returnval.Objects) != 1 || len(r.Returnval.Objects[0].PropSet) != 1 {
			t.Fatalf("%s %s: %v", obj, path, err)
		}
		return r.Returnval.Objects[0].PropSet[0].Val
	}
	pool = read(cluster, "resourcePool").(types.ManagedObjectReference)
	return pool, read(pool, "config").(types.ResourceConfigSpec).Entity, read(pool, "summary").(types.ResourcePoolSummary).Config.Entity
}

// Every cluster's root pool names itself, in both places, not another pool.
func TestRootPoolsReferenceThemselves(t *testing.T) {
	e := startTopology(t, topology.Generate(tenClusters(t), registry.InMemory("pools")))
	if len(e.sim.Clusters) < 2 {
		t.Fatalf("%d clusters", len(e.sim.Clusters))
	}
	for _, cl := range e.sim.Clusters {
		pool, config, summary := poolSelf(t, e, cl.Ref)
		if config == nil || *config != pool {
			t.Errorf("%s: pool %s config.entity %v", cl.Ref, pool, config)
		}
		if summary == nil || *summary != pool {
			t.Errorf("%s: pool %s summary.config.entity %v", cl.Ref, pool, summary)
		}
	}
}

// Building another simulator leaves the pools of a running one alone.
func TestBuildingASimulatorLeavesAnotherPoolsAlone(t *testing.T) {
	first := start(t, "pools-first")
	pool, config, summary := poolSelf(t, first, first.cl().Ref)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			poolSelf(t, first, first.cl().Ref)
		}
	}()
	startTopology(t, topology.Generate(tenClusters(t), registry.InMemory("pools-second")))
	<-done
	after, config2, summary2 := poolSelf(t, first, first.cl().Ref)
	if after != pool || *config2 != pool || *summary2 != pool || *config != pool || *summary != pool {
		t.Errorf("first simulator's pool %s now says config %v, summary %v", pool, config2, summary2)
	}
}
