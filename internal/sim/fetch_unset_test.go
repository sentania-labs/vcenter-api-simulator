package sim_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
