package sim_test

import (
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
