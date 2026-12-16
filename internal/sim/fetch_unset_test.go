package sim_test

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fetchOn sends a urn:vim25 Fetch of one property with a signed-in session.
func fetchOn(t *testing.T, srv *httptest.Server, session, typ, id, prop string) (int, string) {
	t.Helper()
	res, out := postTo(t, srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(
		`<Fetch xmlns="urn:vim25"><_this type="`+typ+`">`+id+`</_this><prop>`+prop+`</prop></Fetch>`),
		&http.Cookie{Name: "vmware_soap_session", Value: session})
	return res.StatusCode, string(out)
}

// A property the vSphere API defines for the type but the cluster has not set
// answers 200 with an empty FetchResponse, as a real vCenter does.
func TestFetchOfUnsetPropertyIsEmptyResponse(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	for _, prop := range []string{"networkBootMode", "hciConfig"} {
		code, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, prop)
		if code != http.StatusOK || !strings.Contains(out, `<FetchResponse xmlns="urn:vim25"></FetchResponse>`) {
			t.Errorf("%s: %d %s", prop, code, out)
		}
	}
	// a property the model has and has set still answers with its value
	if code, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "name"); code != http.StatusOK || !strings.Contains(out, "<returnval") {
		t.Errorf("name: %d %s", code, out)
	}
}

func fetchBody(typ, id, inner string) []byte {
	return soapEnvelope(`<Fetch xmlns="urn:vim25"><_this type="` + typ + `">` + id + `</_this>` + inner + `</Fetch>`)
}

func withSession(s string) *http.Cookie { return &http.Cookie{Name: "vmware_soap_session", Value: s} }

// An unredeemed clone ticket is not a session: the fault stays.
func TestFetchUnsetNotForCloneTicket(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	_, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<AcquireCloneTicket xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></AcquireCloneTicket>`), withSession(session))
	m := regexp.MustCompile(`<returnval>([^<]+)</returnval>`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("no ticket: %s", out)
	}
	code, got := fetchOn(t, e.srv, string(m[1]), "ClusterComputeResource", e.sim.Clusters[0].Ref.Value, "networkBootMode")
	if code != http.StatusInternalServerError {
		t.Errorf("clone ticket: %d %s", code, got)
	}
}

// The answer counts as activity on the session, as any /sdk call does.
func TestFetchUnsetKeepsSessionActive(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	e.sim.SetSessionTimeout(1400 * time.Millisecond)
	cluster := e.sim.Clusters[0].Ref.Value
	time.Sleep(800 * time.Millisecond)
	fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "networkBootMode")
	time.Sleep(800 * time.Millisecond)
	_, out := fetchOn(t, e.srv, session, "SessionManager", "SessionManager", "currentSession")
	if !strings.Contains(out, "<returnval") {
		t.Errorf("session timed out although it was in use: %s", out)
	}
}

// Another path is not the SDK: it stays a 404.
func TestFetchUnsetOnlyOnSDKPath(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	res, out := postTo(t, e.srv, "/sdk-unknown", `"urn:vim25/8.0"`, fetchBody("ClusterComputeResource", e.sim.Clusters[0].Ref.Value, `<prop>networkBootMode</prop>`), withSession(session))
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("/sdk-unknown: %d %s", res.StatusCode, out)
	}
}

// A superclass reference gets the same answer as the exact type.
func TestFetchUnsetSuperclassReference(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	code, out := fetchOn(t, e.srv, session, "ComputeResource", e.sim.Clusters[0].Ref.Value, "networkBootMode")
	if code != http.StatusOK || !strings.Contains(out, `<FetchResponse xmlns="urn:vim25"></FetchResponse>`) {
		t.Errorf("ComputeResource: %d %s", code, out)
	}
}

// Only a real Fetch argument counts.
func TestFetchUnsetDecodesTheFetchArgument(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	id := e.sim.Clusters[0].Ref.Value
	post := func(body []byte) (int, string) {
		res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, body, withSession(session))
		return res.StatusCode, string(out)
	}
	empty := `<FetchResponse xmlns="urn:vim25"></FetchResponse>`
	if code, out := post(fetchBody("ClusterComputeResource", id, `<username>networkBootMode</username>`)); code == http.StatusOK && strings.Contains(out, empty) {
		t.Errorf("a different element was taken as prop: %s", out)
	}
	if code, out := post(fetchBody("ClusterComputeResource", id, `<prop>network<![CDATA[Boot]]>Mode</prop>`)); code != http.StatusOK || !strings.Contains(out, empty) {
		t.Errorf("CDATA in prop: %d %s", code, out)
	}
	// not signed in: the fault of the normal handling stays
	if code, out := fetchOn(t, e.srv, "no-such-session", "ClusterComputeResource", id, "networkBootMode"); code == http.StatusOK {
		t.Errorf("anonymous: %d %s", code, out)
	}
}

// clusterProperties are the names, with the xsi:type of the value, that a real
// vCenter 9.1.1 returns for a ClusterComputeResource with all=true.
var clusterProperties = []struct{ name, typ string }{
	{"actionHistory", "ArrayOfClusterActionHistory"},
	{"alarmActionsEnabled", "xsd:boolean"},
	{"availableField", "ArrayOfCustomFieldDef"},
	{"configIssue", "ArrayOfEvent"},
	{"configManagerEnabled", "xsd:boolean"},
	{"configStatus", "ManagedEntityStatus"},
	{"configuration", "ClusterConfigInfo"},
	{"configurationEx", "ClusterConfigInfoEx"},
	{"customValue", "ArrayOfCustomFieldValue"},
	{"datastore", "ArrayOfManagedObjectReference"},
	{"declaredAlarmState", "ArrayOfAlarmState"},
	{"disabledMethod", "ArrayOfString"},
	{"drsFault", "ArrayOfClusterDrsFaults"},
	{"drsRecommendation", "ArrayOfClusterDrsRecommendation"},
	{"effectiveRole", "ArrayOfInt"},
	{"environmentBrowser", "ManagedObjectReference"},
	{"host", "ArrayOfManagedObjectReference"},
	{"lifecycleManaged", "xsd:boolean"},
	{"migrationHistory", "ArrayOfClusterDrsMigration"},
	{"name", "xsd:string"},
	{"network", "ArrayOfManagedObjectReference"},
	{"overallStatus", "ManagedEntityStatus"},
	{"parent", "ManagedObjectReference"},
	{"permission", "ArrayOfPermission"},
	{"recentTask", "ArrayOfManagedObjectReference"},
	{"recommendation", "ArrayOfClusterRecommendation"},
	{"resourcePool", "ManagedObjectReference"},
	{"summary", "ClusterComputeResourceSummary"},
	{"summaryEx", "ClusterComputeResourceSummary"},
	{"tag", "ArrayOfTag"},
	{"triggeredAlarmState", "ArrayOfAlarmState"},
	{"value", "ArrayOfCustomFieldValue"},
}

// fetchAnswer tells a FetchResponse with a value (and its xsi:type, resolved
// by namespace), an empty FetchResponse and a fault apart.
func fetchAnswer(t *testing.T, out string) (kind, typ string) {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(out))
	kind = "empty"
	for {
		tok, err := d.Token()
		if err != nil {
			return kind, typ
		}
		if se, ok := tok.(xml.StartElement); ok {
			switch se.Name.Local {
			case "Fault":
				return "fault", ""
			case "returnval":
				kind = "value"
				for _, a := range se.Attr {
					if a.Name.Space == "http://www.w3.org/2001/XMLSchema-instance" && a.Name.Local == "type" {
						typ = a.Value
					}
				}
			}
		}
	}
}

// Every property a real ClusterComputeResource has is answered by a Fetch on a
// simulator cluster with a value of the right xsi:type or the empty
// FetchResponse, never a fault. Two are fixed booleans on a real vCenter.
func TestFetchEveryClusterProperty(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	if len(clusterProperties) != 32 {
		t.Fatalf("%d properties, want 32", len(clusterProperties))
	}
	for _, p := range clusterProperties {
		code, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, p.name)
		kind, typ := fetchAnswer(t, out)
		switch {
		case code != http.StatusOK || kind == "fault":
			t.Errorf("%s: %d %.300s", p.name, code, out)
		case kind == "value" && typ != p.typ:
			t.Errorf("%s: xsi:type %q, want %q", p.name, typ, p.typ)
		}
	}
	for name, want := range map[string]string{"configManagerEnabled": "false", "lifecycleManaged": "true"} {
		_, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, name)
		if kind, typ := fetchAnswer(t, out); kind != "value" || typ != "xsd:boolean" || !strings.Contains(out, `>`+want+`</returnval>`) {
			t.Errorf("%s: want xsd:boolean %s: %s", name, want, out)
		}
	}
}

// propSetOf decodes the properties of one RetrievePropertiesEx answer: name to
// xsi:type, and the names listed as missing.
func propSetOf(t *testing.T, out string) (props map[string]string, missing []string) {
	t.Helper()
	props = map[string]string{}
	d := xml.NewDecoder(strings.NewReader(out))
	var stack []string
	var name string
	for {
		tok, err := d.Token()
		if err != nil {
			return
		}
		switch v := tok.(type) {
		case xml.StartElement:
			stack = append(stack, v.Name.Local)
			parent := ""
			if len(stack) > 1 {
				parent = stack[len(stack)-2]
			}
			switch {
			case v.Name.Local == "name" && parent == "propSet":
				var s string
				_ = d.DecodeElement(&s, &v)
				name = s
				stack = stack[:len(stack)-1]
			case v.Name.Local == "val" && parent == "propSet":
				for _, a := range v.Attr {
					if a.Name.Local == "type" && a.Name.Space == "http://www.w3.org/2001/XMLSchema-instance" {
						props[name] = a.Value
					}
				}
			case v.Name.Local == "path" && parent == "missingSet":
				var s string
				_ = d.DecodeElement(&s, &v)
				missing = append(missing, s)
				stack = stack[:len(stack)-1]
			}
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		}
	}
}

func retrieveCluster(t *testing.T, e serviceSim, session, propSet string) string {
	t.Helper()
	res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<RetrievePropertiesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><specSet><propSet><type>ClusterComputeResource</type>`+propSet+`</propSet><objectSet><obj type="ClusterComputeResource">`+e.sim.Clusters[0].Ref.Value+`</obj></objectSet></specSet><options/></RetrievePropertiesEx>`), withSession(session))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("RetrievePropertiesEx %d: %.300s", res.StatusCode, out)
	}
	return string(out)
}

// The collector answers the properties a real cluster has: named in a pathSet
// or listed by all=true, they are present with the value of the Fetch answer
// and are not reported as missing.
func TestCollectorEveryClusterProperty(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	var paths strings.Builder
	for _, p := range clusterProperties {
		paths.WriteString("<pathSet>" + p.name + "</pathSet>")
	}
	for name, spec := range map[string]string{"pathSet": paths.String(), "all": "<all>true</all>"} {
		props, missing := propSetOf(t, retrieveCluster(t, e, session, spec))
		if len(missing) != 0 {
			t.Errorf("%s: missing %v", name, missing)
		}
		for prop, want := range map[string]string{"configManagerEnabled": "xsd:boolean", "lifecycleManaged": "xsd:boolean", "summaryEx": "ClusterComputeResourceSummary"} {
			if props[prop] != want {
				t.Errorf("%s: %s has xsi:type %q, want %q", name, prop, props[prop], want)
			}
		}
	}
	// a name the API does not have is still reported missing
	if _, missing := propSetOf(t, retrieveCluster(t, e, session, "<pathSet>noSuchProperty</pathSet>")); len(missing) != 1 || missing[0] != "noSuchProperty" {
		t.Errorf("unknown name: missing %v", missing)
	}
}

// A name the API does not have for the type is refused as a real vCenter
// refuses it: HTTP 500 with an InvalidRequest fault whose text locates the
// property and the parts of the request around it by line and column.
func TestFetchOfUnknownPropertyIsInvalidRequest(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	body := []byte(`<?xml version='1.0' encoding='UTF-8'?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><Fetch xmlns="urn:vim25"><_this type="ClusterComputeResource">` + cluster + `</_this><prop>noSuchProperty</prop></Fetch></soapenv:Body></soapenv:Envelope>`)
	res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, body, withSession(session))
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/xml; charset=utf-8" && ct != "text/xml;charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	// the position of each element is where it starts in the request: the
	// envelope after the declaration (column 38), the body, and the Fetch
	want := `<faultcode>ServerFaultCode</faultcode><faultstring>
Unable to locate property &quot;noSuchProperty&quot;

while parsing call information for managed property fetch
at line 1, column 128

while parsing SOAP body
at line 1, column 114

while parsing SOAP envelope
at line 1, column 38

while parsing HTTP request before method was determined
at line 1, column 0</faultstring><detail><InvalidRequestFault xmlns="urn:vim25" xsi:type="InvalidRequest"></InvalidRequestFault></detail>`
	if !strings.Contains(string(out), want) {
		t.Errorf("fault differs from the real one:\n%s\nwant to contain:\n%s", out, want)
	}
	// the same name on a type without that property, in a collector read,
	// stays what it is: a missing property of the object
	if _, missing := propSetOf(t, retrieveCluster(t, e, session, "<pathSet>noSuchProperty</pathSet>")); len(missing) != 1 {
		t.Errorf("collector: missing %v", missing)
	}
	// not signed in, the fault of the normal handling stays
	if res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, body); strings.Contains(string(out), "InvalidRequest") {
		t.Errorf("anonymous: %d %s", res.StatusCode, out)
	}
}
