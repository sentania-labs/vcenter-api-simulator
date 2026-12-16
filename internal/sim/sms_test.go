package sim_test

import (
	"encoding/xml"
	"net/http"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

const smsAbout = `<QueryAboutInfo xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`

// A Java client asks the storage monitoring service for its about info. It is
// answered without a session, with the SmsAboutInfo fields in schema order.
func TestSmsQueryAboutInfo(t *testing.T) {
	e := startServices(t)
	res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, pbmEnvelope(smsAbout))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	var env struct {
		Body struct {
			Response struct {
				XMLName   xml.Name
				Returnval struct {
					Attrs    []xml.Attr `xml:",any,attr"`
					Children []struct {
						XMLName xml.Name
						Text    string `xml:",chardata"`
					} `xml:",any"`
				} `xml:"returnval"`
			} `xml:"QueryAboutInfoResponse"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(out, &env); err != nil {
		t.Fatalf("not XML: %v: %s", err, out)
	}
	resp := env.Body.Response
	if resp.XMLName.Space != "urn:sms" {
		t.Errorf("QueryAboutInfoResponse namespace %q, want urn:sms", resp.XMLName.Space)
	}
	// the declared return type is SmsAboutInfo, so no xsi:type is sent
	if len(resp.Returnval.Attrs) != 0 {
		t.Errorf("returnval has attributes %v, want none", resp.Returnval.Attrs)
	}
	if !strings.Contains(string(out), `<QueryAboutInfoResponse xmlns="urn:sms"><returnval>`) {
		t.Errorf("raw answer lacks the urn:sms default namespace on the response: %s", out)
	}
	names := []string{"name", "fullName", "vendor", "apiVersion", "instanceUuid"}
	got := resp.Returnval.Children
	if len(got) != len(names) {
		t.Fatalf("%d children, want %d: %s", len(got), len(names), out)
	}
	for i, n := range names {
		if got[i].XMLName.Local != n || got[i].XMLName.Space != "urn:sms" || got[i].Text == "" {
			t.Errorf("child %d = {%s}%s %q, want non-empty urn:sms %s", i, got[i].XMLName.Space, got[i].XMLName.Local, got[i].Text, n)
		}
	}
}

// Every other operation, target or namespace on /sms/sdk stays unanswered and
// shows in the unanswered capture.
func TestSmsOtherRequestsUnanswered(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true, Unanswered: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	e := startServicesLogged(t, capture)
	others := []string{
		`<QueryStorageManager xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryStorageManager>`,
		`<QuerySessionManager xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QuerySessionManager>`,
		`<QueryAboutInfo xmlns="urn:sms"><_this type="SmsStorageManager">StorageManager</_this></QueryAboutInfo>`,
		`<QueryAboutInfo xmlns="urn:sms"><_this type="SmsServiceInstance">Other</_this></QueryAboutInfo>`,
		`<QueryAboutInfo xmlns="urn:vim25"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`,
		`<QueryAboutInfo xmlns="urn:sms"><_this xmlns:o="urn:other" o:type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`,
		`<QueryAboutInfo xmlns="urn:sms"><_this xmlns="urn:vim25" type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`,
		`<Fetch xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this><prop>content</prop></Fetch>`,
	}
	for _, op := range others {
		res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, pbmEnvelope(op))
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404: %s", op, res.StatusCode, out)
		}
	}
	// the same call on /pbm or /sdk is not the sms service
	if res, _ := postTo(t, e.srv, "/pbm", `"urn:sms/version1"`, pbmEnvelope(smsAbout)); res.StatusCode != http.StatusNotFound {
		t.Errorf("/pbm status %d, want 404", res.StatusCode)
	}
	want := len(others) + 1
	if n := len(capture.Records(true)); n != want {
		t.Errorf("%d unanswered records, want %d", n, want)
	}
	if res, _ := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, pbmEnvelope(smsAbout)); res.StatusCode != http.StatusOK {
		t.Errorf("about status %d", res.StatusCode)
	}
	if n := len(capture.Records(true)); n != want {
		t.Errorf("answered request was captured as unanswered: %d records", n)
	}
}
