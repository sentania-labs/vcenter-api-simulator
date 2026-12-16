package sim_test

import (
	"encoding/xml"
	"net/http"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

func pbmEnvelope(op string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body>` +
		op + `</soapenv:Body></soapenv:Envelope>`)
}

const pbmFetchContent = `<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`

// The first request a Java client sends to the storage policy service is
// answered anonymously with the service content, in schema order.
func TestPbmFetchContent(t *testing.T) {
	e := startServices(t)
	res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(pbmFetchContent))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	var env struct {
		Body struct {
			Response struct {
				XMLName   xml.Name
				Returnval struct {
					Type     string `xml:"type,attr"`
					Children []struct {
						XMLName xml.Name
						Type    string `xml:"type,attr"`
						Text    string `xml:",chardata"`
						Inner   []struct {
							XMLName xml.Name
							Text    string `xml:",chardata"`
						} `xml:",any"`
					} `xml:",any"`
				} `xml:"returnval"`
			} `xml:"FetchResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(out, &env); err != nil {
		t.Fatalf("not XML: %v: %s", err, out)
	}
	resp := env.Body.Response
	if resp.XMLName.Space != "urn:pbm" {
		t.Errorf("FetchResponse namespace %q, want urn:pbm", resp.XMLName.Space)
	}
	if resp.Returnval.Type != "PbmServiceInstanceContent" {
		t.Errorf("returnval type %q, want PbmServiceInstanceContent", resp.Returnval.Type)
	}
	want := []struct{ name, typ, value string }{
		{"aboutInfo", "", ""},
		{"sessionManager", "PbmSessionManager", "SessionManager"},
		{"capabilityMetadataManager", "PbmCapabilityMetadataManager", "CapabilityMetadataManager"},
		{"profileManager", "PbmProfileProfileManager", "ProfileManager"},
		{"complianceManager", "PbmComplianceManager", "complianceManager"},
		{"placementSolver", "PbmPlacementSolver", "placementSolver"},
	}
	got := resp.Returnval.Children
	if len(got) != len(want) {
		t.Fatalf("%d children, want %d: %s", len(got), len(want), out)
	}
	for i, w := range want {
		if got[i].XMLName.Local != w.name || got[i].Type != w.typ || got[i].Text != w.value {
			t.Errorf("child %d = %s type=%q %q, want %s type=%q %q", i, got[i].XMLName.Local, got[i].Type, got[i].Text, w.name, w.typ, w.value)
		}
	}
	about := got[0].Inner
	names := []string{"name", "version", "instanceUuid"}
	if len(about) != len(names) {
		t.Fatalf("aboutInfo has %d children, want %d", len(about), len(names))
	}
	for i, n := range names {
		if about[i].XMLName.Local != n || about[i].Text == "" {
			t.Errorf("aboutInfo child %d = %s %q, want non-empty %s", i, about[i].XMLName.Local, about[i].Text, n)
		}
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
		`<PbmRetrieveServiceContent xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this></PbmRetrieveServiceContent>`,
		`<Fetch xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this><prop>content</prop><prop>x</prop></Fetch>`,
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
	// the answered request is not in the unanswered capture
	if res, _ := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, pbmEnvelope(pbmFetchContent)); res.StatusCode != http.StatusOK {
		t.Errorf("content status %d", res.StatusCode)
	}
	if n := len(capture.Records(true)); n != len(others) {
		t.Errorf("answered request was captured as unanswered: %d records", n)
	}
}
