package sim_test

import (
	"encoding/xml"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

// the shape of a real vCenter 9.1.1 answer to PbmQueryProfile, with made-up ids
const (
	pbmQueryResponse  = `<?xml version='1.0' encoding='UTF-8'?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><PbmQueryProfileResponse xmlns="urn:pbm" xmlns:pbm="urn:pbm">RETURNVALS</PbmQueryProfileResponse></soapenv:Body></soapenv:Envelope>`
	pbmQueryReturnval = `<returnval><uniqueId>PROFILE-ID</uniqueId></returnval>`
)

const pbmQueryRequirement = `<PbmQueryProfile xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this><resourceType><resourceType>STORAGE</resourceType></resourceType><profileCategory>REQUIREMENT</profileCategory></PbmQueryProfile>`

// PbmQueryProfile without a signed-in /sdk session in the vcSessionCookie
// header is refused as a real vCenter refuses it, with the NotAuthenticated
// fault for the profile manager. The fault is an answer.
func TestPbmQueryProfileNeedsSession(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true, Unanswered: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	e := startServicesLogged(t, capture)
	live := sdkLogin(t, e.srv)
	for name, c := range map[string]struct {
		session string
		cookies []*http.Cookie
	}{
		"no session":       {},
		"unknown session":  {session: "no-such-session"},
		"http cookie only": {cookies: []*http.Cookie{{Name: "vmware_soap_session", Value: live}}},
	} {
		res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(c.session, pbmQueryRequirement), c.cookies...)
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", name, res.StatusCode, out)
			continue
		}
		sameAsVCenter(t, out, "vcenter_pbm_fault.xml", e.sim.Topology.InstanceUUID)
		var cookie *http.Cookie
		for _, ck := range res.Cookies() {
			cookie = ck
		}
		if cookie == nil || cookie.Path != "/pbm" {
			t.Errorf("%s: cookie %+v, want one scoped to /pbm", name, cookie)
		}
	}
	if n := len(capture.Records(true)); n != 0 {
		t.Errorf("%d unanswered records, want 0: the fault is an answer", n)
	}
}

// With a signed-in session the storage requirement policies are listed: the
// default vSAN policy of each vSAN cluster, and nothing else.
func TestPbmQueryProfileRequirement(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmQueryRequirement))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	var want []byte
	for _, cl := range e.sim.Topology.Clusters() {
		if cl.PolicyUUID != "" {
			want = append(want, strings.ReplaceAll(pbmQueryReturnval, "PROFILE-ID", cl.PolicyUUID)...)
		}
	}
	if len(want) == 0 {
		t.Fatal("the scenario has no vSAN cluster")
	}
	sameAsVCenterBody(t, out, strings.ReplaceAll(pbmQueryResponse, "RETURNVALS", string(want)))
	// the same ids on every request: they come from the topology
	_, again := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmQueryRequirement))
	sameAsVCenterBody(t, again, strings.ReplaceAll(pbmQueryResponse, "RETURNVALS", string(want)))
}

// A scenario without a vSAN cluster has no policy to list, and the answer is
// an empty list.
func TestPbmQueryProfileRequirementEmpty(t *testing.T) {
	e := startServices(t)
	for _, cl := range e.sim.Topology.Clusters() {
		cl.PolicyUUID = ""
	}
	session := sdkLogin(t, e.srv)
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmQueryRequirement))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	sameAsVCenterBody(t, out, strings.ReplaceAll(pbmQueryResponse, "RETURNVALS", ""))
}

func pbmRetrieveProfiles(ids ...string) string {
	s := `<PbmRetrieveContent xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this>`
	for _, id := range ids {
		s += `<profileIds><uniqueId>` + id + `</uniqueId></profileIds>`
	}
	return s + `</PbmRetrieveContent>`
}

// PbmRetrieveContent for the listed ids answers the PbmCapabilityProfile
// structure of a real vCenter 9.1.1, with the fields in its order.
func TestPbmRetrieveContent(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	id := e.sim.Topology.Clusters()[0].PolicyUUID
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmRetrieveProfiles(id)))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	want, err := os.ReadFile("testdata/vcenter_pbm_content.xml")
	if err != nil {
		t.Fatal(err)
	}
	sameAsVCenterBody(t, out, strings.ReplaceAll(strings.ReplaceAll(string(want), "PROFILE-ID", id), "ID8", id[:8]))
	for _, ck := range res.Cookies() {
		if ck.Path != "/pbm" {
			t.Errorf("cookie %+v not scoped to /pbm", ck)
		}
	}
}

// The session is checked before the ids: without one every id, known or not,
// gets the same NotAuthenticated fault. Signed in, an id the simulator does not
// have gets the InvalidArgument fault the PBM API reference documents (not a
// capture); no id at all is left unanswered.
func TestPbmRetrieveContentSessionAndUnknown(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true, Unanswered: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	e := startServicesLogged(t, capture)
	session := sdkLogin(t, e.srv)
	id := e.sim.Topology.Clusters()[0].PolicyUUID
	const other = "11111111-2222-3333-4444-555555555555"
	for name, ids := range map[string][]string{"known": {id}, "unknown": {other}, "one unknown": {id, other}} {
		for _, s := range []string{"", "no-such-session"} {
			res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(s, pbmRetrieveProfiles(ids...)))
			if res.StatusCode != http.StatusInternalServerError {
				t.Errorf("%s without a session: status %d: %s", name, res.StatusCode, out)
			}
			sameAsVCenter(t, out, "vcenter_pbm_fault.xml", e.sim.Topology.InstanceUUID)
		}
	}
	for name, ids := range map[string][]string{"unknown": {other}, "one unknown": {id, other}} {
		res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmRetrieveProfiles(ids...)))
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", name, res.StatusCode, out)
		}
		sameAsVCenter(t, out, "vcenter_pbm_invalid_argument.xml", e.sim.Topology.InstanceUUID)
	}
	if res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmRetrieveProfiles())); res.StatusCode != http.StatusNotFound {
		t.Errorf("no ids: status %d, want 404: %s", res.StatusCode, out)
	}
	if n := len(capture.Records(true)); n != 1 {
		t.Errorf("%d unanswered records, want 1 (the request without ids)", n)
	}
}

// Kubernetes names are reserved across the vCenter, so two policies never share
// one, even when their cluster names differ only in repeated hyphens.
func TestPbmKubernetesNamesAreUnique(t *testing.T) {
	e := startServices(t)
	dc := e.sim.Topology.Datacenters[0]
	first := dc.Clusters[0]
	second := *first
	first.Name, second.Name = "dc-a", "dc--a"
	second.PolicyUUID = "99999999-8888-7777-6666-555555555555"
	dc.Clusters = append(dc.Clusters, &second)
	session := sdkLogin(t, e.srv)
	_, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, pbmRetrieveProfiles(first.PolicyUUID, second.PolicyUUID)))
	var got struct {
		Body struct {
			R struct {
				P []struct {
					Name  string `xml:"name"`
					K8s   string `xml:"k8sCompliantName"`
					Other string `xml:"otherK8sCompliantNames"`
				} `xml:"returnval"`
			} `xml:"PbmRetrieveContentResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(out, &got); err != nil || len(got.Body.R.P) != 2 {
		t.Fatalf("answer %v: %s", err, out)
	}
	p := got.Body.R.P
	if p[0].Name == p[1].Name || p[0].K8s == p[1].K8s || p[0].Other == p[1].Other {
		t.Errorf("policies share a name: %+v", p)
	}
}

// The simulator models no storage policy components, so listing the data
// service policies answers an empty list. Other categories stay unanswered.
func TestPbmQueryProfileDataServiceEmpty(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true, Unanswered: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	e := startServicesLogged(t, capture)
	session := sdkLogin(t, e.srv)
	query := func(category string) string {
		return strings.Replace(pbmQueryRequirement, "REQUIREMENT", category, 1)
	}
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, query("DATA_SERVICE_POLICY")))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	sameAsVCenterBody(t, out, strings.ReplaceAll(pbmQueryResponse, "RETURNVALS", ""))
	for _, other := range []string{"RESOURCE", "", "requirement"} {
		if res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(session, query(other))); res.StatusCode != http.StatusNotFound {
			t.Errorf("category %q: status %d, want 404: %s", other, res.StatusCode, out)
		}
	}
	if n := len(capture.Records(true)); n != 3 {
		t.Errorf("%d unanswered records, want 3", n)
	}
}
