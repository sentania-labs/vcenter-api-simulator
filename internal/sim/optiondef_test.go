package sim_test

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"

	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
)

// xnode is an XML element with its attributes and children.
type xnode struct {
	name  string
	xsi   string
	kids  []*xnode
	text  string
	owner string
}

func parseXML(t *testing.T, doc []byte) *xnode {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(string(doc)))
	root := &xnode{}
	stack := []*xnode{root}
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
			n := &xnode{name: tk.Name.Local}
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

func (n *xnode) child(name string) *xnode {
	for _, k := range n.kids {
		if k.name == name {
			return k
		}
	}
	return nil
}

// optionFields lists the elements each option type must carry, after
// valueIsReadonly, which every one of them leads with.
var optionFields = map[string][]string{
	"BoolOption":   {"supported", "defaultValue"},
	"IntOption":    {"min", "max", "defaultValue"},
	"LongOption":   {"min", "max", "defaultValue"},
	"FloatOption":  {"min", "max", "defaultValue"},
	"StringOption": {"defaultValue"},
	"ChoiceOption": {"choiceInfo", "defaultIndex"},
}

// optionDefProblems walks one answer and lists every OptionDef whose shape a
// vim client cannot read, naming the owner, the key and what is wrong. An empty
// definition counts, and definitions nested in another one are checked too.
func optionDefProblems(t *testing.T, owner string, doc []byte) (defs int, problems []string) {
	t.Helper()
	names := func(n *xnode) []string {
		var l []string
		for _, k := range n.kids {
			l = append(l, k.name)
		}
		return l
	}
	var walk func(n *xnode)
	walk = func(n *xnode) {
		if (n.name == "optionDef" || n.name == "OptionDef" || n.name == "supportedAdvancedOptions" || n.xsi == "OptionDef") && !strings.HasPrefix(n.xsi, "ArrayOf") {
			defs++
			key := ""
			if k := n.child("key"); k != nil {
				key = strings.TrimSpace(k.text)
			}
			who := fmt.Sprintf("%s %s %q", owner, n.name, key)
			if got := names(n); len(got) != 4 || strings.Join(got, ",") != "label,summary,key,optionType" {
				problems = append(problems, fmt.Sprintf("%s: children are %v, want label, summary, key, optionType in that order", who, got))
			}
			if ot := n.child("optionType"); ot != nil {
				want := append([]string{"valueIsReadonly"}, optionFields[ot.xsi]...)
				switch {
				case optionFields[ot.xsi] == nil:
					problems = append(problems, fmt.Sprintf("%s: optionType type %q is not a concrete option type in the XML Schema instance namespace", who, ot.xsi))
				case !strings.HasPrefix(strings.Join(names(ot), ",")+",", strings.Join(want, ",")+","):
					problems = append(problems, fmt.Sprintf("%s: %s children are %v, want to start with %v", who, ot.xsi, names(ot), want))
				}
			}
		}
		for _, k := range n.kids {
			walk(k)
		}
	}
	walk(parseXML(t, doc))
	return defs, problems
}

const wrapXSI = `<r xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:o="urn:other">%s</r>`

// The checker itself: each malformed shape is caught, and a good one is not.
func TestOptionDefCheckerCatchesMalformedDefinitions(t *testing.T) {
	good := `<optionDef><label>l</label><summary>s</summary><key>k</key><optionType xsi:type="StringOption"><valueIsReadonly>false</valueIsReadonly><defaultValue></defaultValue></optionType></optionDef>`
	for name, c := range map[string]struct {
		xml  string
		want int
	}{
		"good":              {good, 0},
		"empty alongside":   {good + `<optionDef/>`, 1},
		"no type":           {`<optionDef><label/><summary/><key>k</key></optionDef>`, 1},
		"untyped":           {`<optionDef><label/><summary/><key>k</key><optionType><valueIsReadonly>false</valueIsReadonly></optionType></optionDef>`, 1},
		"foreign xsi":       {strings.ReplaceAll(good, "xsi:type", "o:type"), 1},
		"no readonly":       {`<optionDef><label/><summary/><key>k</key><optionType xsi:type="StringOption"><defaultValue/></optionType></optionDef>`, 1},
		"no default":        {`<optionDef><label/><summary/><key>k</key><optionType xsi:type="StringOption"><valueIsReadonly>false</valueIsReadonly></optionType></optionDef>`, 1},
		"wrong order":       {`<optionDef><key>k</key><label/><summary/><optionType xsi:type="StringOption"><valueIsReadonly>false</valueIsReadonly><defaultValue/></optionType></optionDef>`, 1},
		"nested untyped":    {`<host>` + strings.Replace(good, `</optionDef>`, `<supportedAdvancedOptions><label/><summary/><key>n</key></supportedAdvancedOptions></optionDef>`, 1) + `</host>`, 2},
		"bool incomplete":   {`<optionDef><label/><summary/><key>k</key><optionType xsi:type="BoolOption"><valueIsReadonly>false</valueIsReadonly><supported>true</supported></optionType></optionDef>`, 1},
		"choice incomplete": {`<optionDef><label/><summary/><key>k</key><optionType xsi:type="ChoiceOption"><valueIsReadonly>false</valueIsReadonly><choiceInfo/></optionType></optionDef>`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			_, p := optionDefProblems(t, "x", []byte(fmt.Sprintf(wrapXSI, c.xml)))
			if len(p) < c.want || (c.want == 0 && len(p) != 0) {
				t.Errorf("%d problems, want %d: %v", len(p), c.want, p)
			}
		})
	}
}

// Every OptionDef the simulator sends names a concrete option type with its own
// required fields, and carries label, summary and key, whether it is read with
// RetrievePropertiesEx or arrives in the first WaitForUpdatesEx set.
func TestEveryOptionDefCarriesItsOptionType(t *testing.T) {
	e := start(t, "optdef")
	ctx := context.Background()
	c := e.client
	pc := c.ServiceContent.PropertyCollector
	cv, err := methods.CreateContainerView(ctx, c, &types.CreateContainerView{This: *c.ServiceContent.ViewManager, Container: c.ServiceContent.RootFolder, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
		PropSet:   []types.PropertySpec{{Type: "ManagedEntity", PathSet: []string{"name"}}},
		ObjectSet: []types.ObjectSpec{{Obj: cv.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	objs := []types.ManagedObjectReference{c.ServiceContent.RootFolder}
	types_ := map[string]bool{}
	for _, o := range res.Returnval.Objects {
		objs = append(objs, o.Obj)
		types_[o.Obj.Type] = true
	}
	// the option managers: the service's own and each host's advanced options
	if c.ServiceContent.Setting != nil {
		objs = append(objs, *c.ServiceContent.Setting)
	}
	for _, h := range e.cl().Hosts {
		r, err := methods.RetrievePropertiesEx(ctx, c, &types.RetrievePropertiesEx{This: pc, SpecSet: []types.PropertyFilterSpec{{
			PropSet: []types.PropertySpec{{Type: "HostSystem", PathSet: []string{"configManager.advancedOption"}}}, ObjectSet: []types.ObjectSpec{{Obj: h}},
		}}})
		if err != nil || len(r.Returnval.Objects) != 1 || len(r.Returnval.Objects[0].PropSet) != 1 {
			t.Fatalf("host %s advanced option: %v", h, err)
		}
		if m, ok := r.Returnval.Objects[0].PropSet[0].Val.(types.ManagedObjectReference); ok {
			objs = append(objs, m)
		}
	}
	defs := 0
	var problems []string
	for _, o := range objs {
		n, p := optionDefProblems(t, o.Type+" "+o.Value, e.retrieveAll(o.Type, o.Value))
		defs += n
		problems = append(problems, p...)
	}
	// the first WaitForUpdatesEx set, over every type the inventory holds
	var specs []types.PropertySpec
	var names []string
	for k := range types_ {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		specs = append(specs, types.PropertySpec{Type: k, All: types.NewBool(true)})
	}
	if _, err := methods.CreateFilter(ctx, c, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{
		PropSet:   specs,
		ObjectSet: []types.ObjectSpec{{Obj: cv.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}}); err != nil {
		t.Fatal(err)
	}
	for version := ""; ; {
		_, body := e.post("/sdk", fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><version>%s</version><options><maxWaitSeconds>0</maxWaitSeconds></options></WaitForUpdatesEx></soapenv:Body></soapenv:Envelope>`, version))
		if !strings.Contains(string(body), "WaitForUpdatesExResponse") {
			t.Fatalf("WaitForUpdatesEx: %.300s", body)
		}
		n, p := optionDefProblems(t, "update set", body)
		defs += n
		problems = append(problems, p...)
		break
	}
	if defs == 0 {
		t.Fatal("no OptionDef found anywhere; the check proves nothing")
	}
	sort.Strings(problems)
	if len(problems) > 0 {
		t.Errorf("%d of %d option definitions are unreadable:\n%s", len(problems), defs, strings.Join(problems, "\n"))
	}
}
