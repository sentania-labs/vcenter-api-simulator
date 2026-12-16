package sim_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

func pbmEnvelope(op string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body>` +
		op + `</soapenv:Body></soapenv:Envelope>`)
}

const pbmFetchContent = `<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`

// The first request a Java client sends to the storage policy service is
// answered anonymously with the service content, exactly as a real vCenter
// 9.1.1 answers it: the type with the pbm prefix and the replication manager
// last.
func TestPbmFetchContent(t *testing.T) {
	e := startServices(t)
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(pbmFetchContent))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	sameAsVCenter(t, out, "vcenter_pbm_fetch.xml", e.sim.Topology.InstanceUUID)
	if !strings.Contains(string(out), `<returnval xsi:type="pbm:PbmServiceInstanceContent">`) {
		t.Errorf("raw answer lacks the pbm-prefixed xsi:type: %s", out)
	}
}

const pbmRetrieveContent = `<PbmRetrieveServiceContent xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this></PbmRetrieveServiceContent>`

// PbmRetrieveServiceContent is answered anonymously with the same content and
// no xsi:type, as a real vCenter 9.1.1 answers it.
func TestPbmRetrieveServiceContent(t *testing.T) {
	e := startServices(t)
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(pbmRetrieveContent))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	sameAsVCenter(t, out, "vcenter_pbm_retrieve.xml", e.sim.Topology.InstanceUUID)
	if strings.Contains(string(out), "xsi:type") {
		t.Errorf("answer carries an xsi:type: %s", out)
	}
	if res.Header.Get("Content-Type") != "text/xml;charset=utf-8" {
		t.Errorf("Content-Type %q", res.Header.Get("Content-Type"))
	}
	var cookie bool
	for _, ck := range res.Cookies() {
		cookie = cookie || ck.Name == "vmware_soap_session"
	}
	if !cookie {
		t.Error("no session cookie")
	}
}

// Any other property, target, namespace or operation on /pbm stays unanswered
// and shows in the unanswered capture.
func TestPbmOtherRequestsUnanswered(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true, Unanswered: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	e := startServicesLogged(t, capture)
	others := []string{
		`<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>other</prop></Fetch>`,
		`<Fetch xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this><prop>content</prop></Fetch>`,
		`<Fetch xmlns="urn:vim25"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`,
		`<PbmRetrieveServiceContent xmlns="urn:vim25"><_this type="PbmServiceInstance">ServiceInstance</_this></PbmRetrieveServiceContent>`,
		`<PbmRetrieveServiceContent xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this></PbmRetrieveServiceContent>`,
		`<PbmRetrieveServiceContent xmlns="urn:pbm"><_this type="PbmServiceInstance">Other</_this></PbmRetrieveServiceContent>`,
		`<PbmRetrieveServiceContent xmlns="urn:pbm"><_this xmlns:o="urn:other" o:type="PbmServiceInstance">ServiceInstance</_this></PbmRetrieveServiceContent>`,
		`<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop><prop>x</prop></Fetch>`,
		`<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop xmlns="urn:vim25">content</prop></Fetch>`,
		`<Fetch xmlns="urn:pbm"><_this xmlns:o="urn:other" o:type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`,
		`<Fetch xmlns="urn:pbm"><_this xmlns="urn:vim25" type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`,
	}
	for _, op := range others {
		res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(op))
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404: %s", op, res.StatusCode, out)
		}
	}
	if n := len(capture.Records(true)); n != len(others) {
		t.Errorf("%d unanswered records, want %d", n, len(others))
	}
	// the answered requests are not in the unanswered capture
	for _, op := range []string{pbmFetchContent, pbmRetrieveContent} {
		if res, _ := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(op)); res.StatusCode != http.StatusOK {
			t.Errorf("content status %d", res.StatusCode)
		}
	}
	if n := len(capture.Records(true)); n != len(others) {
		t.Errorf("answered request was captured as unanswered: %d records", n)
	}
}
