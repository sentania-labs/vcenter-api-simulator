package sim_test

import (
	"net/http"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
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
