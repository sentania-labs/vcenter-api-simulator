package sim_test

import (
	"encoding/xml"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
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
	// a name that is not in the API for the type still faults
	code, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "noSuchProperty")
	if code != http.StatusInternalServerError || !strings.Contains(out, "InvalidProperty") {
		t.Errorf("unknown property: %d %s", code, out)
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

// A value the model holds is the answer; the fixed value is only for a cluster
// that has none.
func TestFetchLifecycleManagedKeepsModelValue(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	sim.SetClusterLifecycleManaged(e.sim, 0, false)
	_, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "lifecycleManaged")
	if kind, typ := fetchAnswer(t, out); kind != "value" || typ != "xsd:boolean" || !strings.Contains(out, ">false</returnval>") {
		t.Errorf("model false: %s", out)
	}
}

// Without a session the fixed names, and summaryEx, fault as before.
func TestFetchFixedNamesNeedASession(t *testing.T) {
	e := startServices(t)
	cluster := e.sim.Clusters[0].Ref.Value
	for _, prop := range []string{"configManagerEnabled", "lifecycleManaged", "summaryEx"} {
		for _, session := range []string{"", "no-such-session"} {
			code, out := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, prop)
			if kind, _ := fetchAnswer(t, out); code == http.StatusOK || kind != "fault" {
				t.Errorf("%s with session %q: %d %.200s", prop, session, code, out)
			}
		}
	}
}

// Only the prop element of the Fetch counts: another element of that name in
// the SOAP header changes nothing.
func TestFetchIgnoresPropInTheHeader(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	body := []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header><prop xmlns="urn:x">summaryEx</prop></soapenv:Header><soapenv:Body><Fetch xmlns="urn:vim25"><_this type="ClusterComputeResource">` + cluster + `</_this><prop>name</prop></Fetch></soapenv:Body></soapenv:Envelope>`)
	_, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, body, withSession(session))
	if kind, typ := fetchAnswer(t, string(out)); kind != "value" || typ != "xsd:string" {
		t.Errorf("name with a header prop: %s", out)
	}
}

// summaryEx, and the fixed names, answer for a superclass reference and with
// CDATA in the property name, like the other names.
func TestFetchSummaryExForms(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	cluster := e.sim.Clusters[0].Ref.Value
	post := func(typ, prop string) string {
		res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, fetchBody(typ, cluster, `<prop>`+prop+`</prop>`), withSession(session))
		if res.StatusCode != http.StatusOK {
			t.Errorf("%s %s: %d %.200s", typ, prop, res.StatusCode, out)
		}
		return string(out)
	}
	for _, typ := range []string{"ClusterComputeResource", "ComputeResource"} {
		for _, prop := range []string{"summaryEx", "summary<![CDATA[Ex]]>"} {
			if kind, vt := fetchAnswer(t, post(typ, prop)); kind != "value" || vt != "ClusterComputeResourceSummary" {
				t.Errorf("%s %s: %s %s", typ, prop, kind, vt)
			}
		}
		if kind, vt := fetchAnswer(t, post(typ, "config<![CDATA[ManagerEnabled]]>")); kind != "value" || vt != "xsd:boolean" {
			t.Errorf("%s configManagerEnabled: %s %s", typ, kind, vt)
		}
	}
	// the same value as summary
	_, a := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "summaryEx")
	_, b := fetchOn(t, e.srv, session, "ClusterComputeResource", cluster, "summary")
	if a != b {
		t.Errorf("summaryEx differs from summary:\n%s\n%s", a, b)
	}
}
