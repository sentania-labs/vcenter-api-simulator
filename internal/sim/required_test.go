package sim_test

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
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

// wireNode is an XML element with its xsi:type (only when it names the XML
// Schema instance namespace), children and text.
type wireNode struct {
	name string
	xsi  string
	kids []*wireNode
	text string
}

func parseWire(t *testing.T, doc []byte) *wireNode {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(string(doc)))
	root := &wireNode{}
	stack := []*wireNode{root}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return root
		}
		if err != nil {
			t.Fatalf("answer is not well-formed XML: %v", err)
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			n := &wireNode{name: tk.Name.Local}
			for _, a := range tk.Attr {
				if a.Name.Local == "type" && a.Name.Space == "http://www.w3.org/2001/XMLSchema-instance" {
					n.xsi = a.Value
				}
			}
			p := stack[len(stack)-1]
			p.kids = append(p.kids, n)
			stack = append(stack, n)
		case xml.CharData:
			stack[len(stack)-1].text += string(tk)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		}
	}
}

func (n *wireNode) child(name string) *wireNode {
	for _, k := range n.kids {
		if k.name == name {
			return k
		}
	}
	return nil
}

const wireWrapXSI = `<r xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">%s</r>`

// find returns every node in the tree with this element name.
func (n *wireNode) find(name string) []*wireNode {
	var out []*wireNode
	if n.name == name {
		out = append(out, n)
	}
	for _, k := range n.kids {
		out = append(out, k.find(name)...)
	}
	return out
}

// needKids reports each of the named children that n lacks, in order.
func needKids(who string, n *wireNode, want ...string) (p []string) {
	if n == nil {
		return []string{who + " is absent"}
	}
	got := []string{}
	for _, k := range n.kids {
		got = append(got, k.name)
	}
	if len(got) < len(want) || strings.Join(got[:len(want)], ",") != strings.Join(want, ",") {
		p = append(p, fmt.Sprintf("%s children are %v, want to start with %v", who, got, want))
	}
	return p
}

// switchConfigProblems checks, in the wire XML of one answer, the children the
// schema requires of the switch's uplink policy and default port setting, and
// that the typed elements name their type in the XML Schema instance namespace.
func switchConfigProblems(t *testing.T, doc []byte) (found int, p []string) {
	t.Helper()
	root := parseWire(t, doc)
	pols := root.find("uplinkPortPolicy")
	sets := root.find("defaultPortConfig")
	// a vDS config carries both; a portgroup's defaultPortConfig is not the switch's
	for _, n := range pols {
		found++
		if n.xsi != "DVSNameArrayUplinkPortPolicy" {
			p = append(p, fmt.Sprintf("uplinkPortPolicy type %q", n.xsi))
		}
		names := n.find("uplinkPortName")
		if len(names) == 0 {
			p = append(p, "uplinkPortPolicy has no uplinkPortName")
		}
		for _, u := range names {
			if strings.TrimSpace(u.text) == "" {
				p = append(p, "an uplinkPortName is empty")
			}
		}
	}
	for _, n := range sets {
		if len(root.find("uplinkPortPolicy")) == 0 {
			break
		}
		found++
		if n.xsi != "VMwareDVSPortSetting" {
			p = append(p, fmt.Sprintf("defaultPortConfig type %q", n.xsi))
		}
		vlan := n.child("vlan")
		if vlan == nil || vlan.xsi != "VmwareDistributedVirtualSwitchVlanIdSpec" {
			p = append(p, fmt.Sprintf("vlan %v is not a typed VlanIdSpec", vlan))
		} else {
			p = append(p, needKids("vlan", vlan, "inherited", "vlanId")...)
		}
		team := n.child("uplinkTeamingPolicy")
		p = append(p, needKids("uplinkTeamingPolicy", team, "inherited")...)
		if team != nil {
			for _, name := range []string{"policy", "reversePolicy", "notifySwitches", "rollingOrder"} {
				p = append(p, needKids("uplinkTeamingPolicy."+name, team.child(name), "inherited", "value")...)
			}
		}
	}
	return found, p
}

// The checker catches each required child missing from the wire XML.
func TestSwitchConfigCheckerSeesMissingChildren(t *testing.T) {
	wrap := func(pol, vlan, team string) []byte {
		return []byte(fmt.Sprintf(wireWrapXSI, `<uplinkPortPolicy xsi:type="DVSNameArrayUplinkPortPolicy">`+pol+`</uplinkPortPolicy><defaultPortConfig xsi:type="VMwareDVSPortSetting">`+vlan+team+`</defaultPortConfig>`))
	}
	pol := `<uplinkPortName>uplink1</uplinkPortName>`
	vlan := `<vlan xsi:type="VmwareDistributedVirtualSwitchVlanIdSpec"><inherited>false</inherited><vlanId>0</vlanId></vlan>`
	pe := `<inherited>false</inherited><value>x</value>`
	team := `<uplinkTeamingPolicy><inherited>false</inherited><policy>` + pe + `</policy><reversePolicy>` + pe + `</reversePolicy><notifySwitches>` + pe + `</notifySwitches><rollingOrder>` + pe + `</rollingOrder></uplinkTeamingPolicy>`
	if _, p := switchConfigProblems(t, wrap(pol, vlan, team)); len(p) != 0 {
		t.Fatalf("a good config is refused: %v", p)
	}
	for name, doc := range map[string][]byte{
		"no uplink names": wrap("", vlan, team),
		"empty vlan":      wrap(pol, `<vlan xsi:type="VmwareDistributedVirtualSwitchVlanIdSpec"></vlan>`, team),
		"untyped vlan":    wrap(pol, strings.Replace(vlan, ` xsi:type="VmwareDistributedVirtualSwitchVlanIdSpec"`, "", 1), team),
		"no vlanId":       wrap(pol, strings.Replace(vlan, `<vlanId>0</vlanId>`, "", 1), team),
		"no teaming":      wrap(pol, vlan, ""),
		"policy no flag":  wrap(pol, vlan, strings.Replace(team, `<policy>`+pe, `<policy><value>x</value>`, 1)),
	} {
		if len(doc) == 0 {
			continue
		}
		if _, p := switchConfigProblems(t, doc); len(p) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
}

// On every path that serves the switch's config (Fetch, RetrievePropertiesEx
// and the first WaitForUpdatesEx set) the wire XML carries the uplink policy
// and the port setting with every child the schema requires.
func TestSwitchConfigWireXML(t *testing.T) {
	e := start(t, "switch-wire")
	ctx := context.Background()
	c := e.client
	view, err := methods.CreateContainerView(ctx, c, &types.CreateContainerView{This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder, Recursive: true, Type: []string{"DistributedVirtualSwitch"}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: c.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: "ContainerView", PathSet: []string{"view"}}},
		ObjectSet: []types.ObjectSpec{{Obj: view.Returnval}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	dvs := r.Returnval.Objects[0].PropSet[0].Val.(types.ArrayOfManagedObjectReference).ManagedObjectReference[0]
	if _, err := methods.CreateFilter(ctx, c, &types.CreateFilter{This: c.ServiceContent.PropertyCollector, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "DistributedVirtualSwitch", PathSet: []string{"config"}}},
		ObjectSet: []types.ObjectSpec{{Obj: dvs}},
	}}); err != nil {
		t.Fatal(err)
	}
	_, fetch := e.post("/sdk", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><Fetch xmlns="urn:vim25"><_this type="DistributedVirtualSwitch">%s</_this><prop>config</prop></Fetch></soapenv:Body></soapenv:Envelope>`, dvs.Value))
	_, update := e.post("/sdk", `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><version></version><options><maxWaitSeconds>0</maxWaitSeconds></options></WaitForUpdatesEx></soapenv:Body></soapenv:Envelope>`)
	for name, doc := range map[string][]byte{
		"Fetch":                fetch,
		"RetrievePropertiesEx": e.retrieveAll("DistributedVirtualSwitch", dvs.Value),
		"WaitForUpdatesEx":     update,
	} {
		found, p := switchConfigProblems(t, doc)
		if found != 2 {
			t.Errorf("%s: found %d of the 2 objects: %.300s", name, found, doc)
		}
		if len(p) > 0 {
			t.Errorf("%s: %s", name, strings.Join(p, "; "))
		}
	}
}
