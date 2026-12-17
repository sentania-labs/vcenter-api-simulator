package sim_test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

const smsAbout = `<QueryAboutInfo xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`

// smsEnvelope is a request with the session in the SOAP header the way a
// Java client sends it, or without one when session is empty.
func smsEnvelope(session, op string) []byte {
	header := ""
	if session != "" {
		header = `<soapenv:Header><vcSessionCookie xmlns="urn:vim25">` + session + `</vcSessionCookie></soapenv:Header>`
	}
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">` +
		header + `<soapenv:Body>` + op + `</soapenv:Body></soapenv:Envelope>`)
}

// rawTokens lists the tokens of an XML document with their prefixes as
// written, attributes sorted and the declaration left out, so that two
// documents compare equal when they differ only in how an empty element is
// written.
func rawTokens(t *testing.T, doc []byte) []string {
	t.Helper()
	d := xml.NewDecoder(bytes.NewReader(doc))
	var out []string
	for {
		tok, err := d.RawToken()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("not XML: %v: %s", err, doc)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			// attribute order carries no meaning, and the shared encoder
			// declares the envelope namespaces in another order
			attrs := make([]string, 0, len(v.Attr))
			for _, a := range v.Attr {
				attrs = append(attrs, fmt.Sprintf("%s:%s=%q", a.Name.Space, a.Name.Local, a.Value))
			}
			sort.Strings(attrs)
			out = append(out, "<"+v.Name.Space+":"+v.Name.Local+" "+strings.Join(attrs, " ")+">")
		case xml.EndElement:
			out = append(out, "</"+v.Name.Space+":"+v.Name.Local+">")
		case xml.CharData:
			if s := strings.TrimSpace(string(v)); s != "" {
				out = append(out, "text:"+s)
			}
		}
	}
}

// sameAsVCenter compares an answer with a body a real vCenter 9.1.1 sent,
// kept in testdata with the instance UUID replaced by INSTANCE-UUID.
func sameAsVCenter(t *testing.T, got []byte, file, uuid string, drop ...string) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatal(err)
	}
	want = bytes.ReplaceAll(want, []byte("INSTANCE-UUID"), []byte(uuid))
	// drop names text of the real body that is not yet reproduced
	for _, d := range drop {
		want = bytes.ReplaceAll(want, []byte(d), nil)
	}
	g, w := rawTokens(t, got), rawTokens(t, want)
	if strings.Join(g, "\n") != strings.Join(w, "\n") {
		t.Errorf("answer differs from the real vCenter body %s\ngot:  %s\nwant: %s", file, got, want)
	}
}

// sameAsVCenterBody compares an answer with an expected document given as text.
func sameAsVCenterBody(t *testing.T, got []byte, want string) {
	t.Helper()
	g, w := rawTokens(t, got), rawTokens(t, []byte(want))
	if strings.Join(g, "\n") != strings.Join(w, "\n") {
		t.Errorf("answer differs from the real vCenter shape\ngot:  %s\nwant: %s", got, want)
	}
}

// Without a session in the vcSessionCookie SOAP header the real server
// answers 500 with a NotAuthenticated fault. The HTTP session cookie alone
// does not sign the call in.
func TestSmsQueryAboutInfoNeedsSession(t *testing.T) {
	e := startServices(t)
	live := sdkLogin(t, e.srv)
	cases := map[string][]byte{
		"no session":       smsEnvelope("", smsAbout),
		"unknown session":  smsEnvelope("no-such-session", smsAbout),
		"http cookie only": smsEnvelope("", smsAbout),
	}
	for name, body := range cases {
		var cookies []*http.Cookie
		if name == "http cookie only" {
			cookies = append(cookies, &http.Cookie{Name: "vmware_soap_session", Value: live})
		}
		res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, body, cookies...)
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", name, res.StatusCode, out)
			continue
		}
		sameAsVCenter(t, out, "vcenter_sms_fault.xml", e.sim.Topology.InstanceUUID)
	}
}

// Every other operation, target or namespace on /sms/sdk stays unanswered and
// shows in the unanswered capture. The not-authenticated fault is an answer.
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
	session := sdkLogin(t, e.srv)
	for _, op := range others {
		for _, s := range []string{"", session} {
			res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(s, op))
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404: %s", op, res.StatusCode, out)
			}
		}
	}
	// the same call on /pbm is not the sms service
	if res, _ := postTo(t, e.srv, "/pbm", `"urn:sms/version1"`, smsEnvelope("", smsAbout)); res.StatusCode != http.StatusNotFound {
		t.Errorf("/pbm status %d, want 404", res.StatusCode)
	}
	want := 2*len(others) + 1
	if n := len(capture.Records(true)); n != want {
		t.Errorf("%d unanswered records, want %d", n, want)
	}
	for _, s := range []string{"", session} {
		if res, _ := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(s, smsAbout)); res.StatusCode == http.StatusNotFound {
			t.Errorf("about status %d", res.StatusCode)
		}
	}
	if n := len(capture.Records(true)); n != want {
		t.Errorf("answered request was captured as unanswered: %d records", n)
	}
}

// With a live /sdk session in the vcSessionCookie header the call is answered
// with the values and order of a real vCenter.
func TestSmsQueryAboutInfoWithSession(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(session, smsAbout))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, out)
	}
	sameAsVCenter(t, out, "vcenter_sms_about.xml", e.sim.Topology.InstanceUUID)
}

// A session that has timed out gets the same fault as an unknown one.
func TestSmsQueryAboutInfoExpiredSession(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	e.sim.SetSessionTimeout(time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(session, smsAbout))
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500: %s", res.StatusCode, out)
	}
	sameAsVCenter(t, out, "vcenter_sms_fault.xml", e.sim.Topology.InstanceUUID)
}

// A client that only makes storage calls keeps its session: each answered call
// counts as activity, on /sms/sdk and on /pbm, so traffic that spans more than
// one timeout interval stays signed in, also as /sdk sees it. Once the traffic
// stops the session times out as before.
func TestStorageCallsKeepSessionAlive(t *testing.T) {
	for name, call := range map[string]struct{ path, op string }{
		"sms": {"/sms/sdk", smsAbout},
		"pbm": {"/pbm", pbmQueryRequirement},
	} {
		t.Run(name, func(t *testing.T) {
			e := startServices(t)
			session := sdkLogin(t, e.srv)
			e.sim.SetSessionTimeout(600 * time.Millisecond)
			for i := 0; i < 6; i++ {
				time.Sleep(150 * time.Millisecond)
				if res, out := postTo(t, e.srv, call.path, `"urn:x/version1"`, smsEnvelope(session, call.op)); res.StatusCode != http.StatusOK {
					t.Fatalf("call %d status %d, want the session kept alive: %s", i+1, res.StatusCode, out)
				}
			}
			// 900ms after the login: /sdk has not seen the session since
			_, out := fetchOn(t, e.srv, session, "SessionManager", "SessionManager", "currentSession")
			if !strings.Contains(out, "<returnval") {
				t.Errorf("/sdk timed the session out although the storage service was using it: %s", out)
			}
			time.Sleep(900 * time.Millisecond)
			if res, out := postTo(t, e.srv, call.path, `"urn:x/version1"`, smsEnvelope(session, call.op)); res.StatusCode != http.StatusInternalServerError {
				t.Errorf("idle session status %d, want 500: %s", res.StatusCode, out)
			}
		})
	}
}

// Each answer of the storage services carries the Content-Type and the
// anonymous session cookie a real vCenter sets. The cookie signs nothing in.
func TestStorageServicesAnswerHeaders(t *testing.T) {
	e := startServices(t)
	live := sdkLogin(t, e.srv)
	calls := []struct {
		name, path string
		body       []byte
		status     int
	}{
		{"sms fault", "/sms/sdk", smsEnvelope("", smsAbout), http.StatusInternalServerError},
		{"sms answer", "/sms/sdk", smsEnvelope(live, smsAbout), http.StatusOK},
		{"pbm answer", "/pbm", pbmEnvelope(pbmFetchContent), http.StatusOK},
	}
	for _, c := range calls {
		res, out := postTo(t, e.srv, c.path, `"urn:x/version1"`, c.body)
		if res.StatusCode != c.status {
			t.Errorf("%s: status %d, want %d: %s", c.name, res.StatusCode, c.status, out)
		}
		if ct := res.Header.Get("Content-Type"); ct != "text/xml;charset=utf-8" {
			t.Errorf("%s: Content-Type %q", c.name, ct)
		}
		var cookie *http.Cookie
		for _, ck := range res.Cookies() {
			if ck.Name == "vmware_soap_session" {
				cookie = ck
			}
		}
		if cookie == nil || len(cookie.Value) != 36 || !cookie.Secure || !cookie.HttpOnly {
			t.Errorf("%s: session cookie %+v, want 36 characters, Secure and HttpOnly", c.name, cookie)
			continue
		}
		// neither as an HTTP cookie nor as the session id does it sign in
		for _, body := range [][]byte{smsEnvelope(cookie.Value, smsAbout)} {
			res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, body, cookie)
			if res.StatusCode != http.StatusInternalServerError {
				t.Errorf("%s: the issued cookie signed in: status %d: %s", c.name, res.StatusCode, out)
			}
		}
	}
}

// The cookie of the storage services must not replace the /sdk login cookie
// in a client's jar: it is scoped to its own service path.
func TestStorageServicesCookieKeepsSdkLogin(t *testing.T) {
	e := startServices(t)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := url.Parse("https://vc.example.test")
	at := func(path string) *url.URL { u := *base; u.Path = path; return &u }
	// the login cookie as the /sdk answer sets it
	res, _ := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<Login xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><userName>operator</userName><password>s3cret</password></Login>`))
	jar.SetCookies(at("/sdk"), res.Cookies())
	login := jar.Cookies(at("/sdk"))
	if len(login) != 1 {
		t.Fatalf("login cookies %v", login)
	}
	calls := []struct {
		path string
		body []byte
	}{
		{"/pbm", pbmEnvelope(pbmFetchContent)},
		{"/pbm", pbmEnvelope(pbmRetrieveContent)},
		{"/sms/sdk", smsEnvelope("", smsAbout)},
		{"/sms/sdk", smsEnvelope(login[0].Value, smsAbout)},
	}
	for _, c := range calls {
		res, _ := postTo(t, e.srv, c.path, `"urn:x/version1"`, c.body)
		jar.SetCookies(at(c.path), res.Cookies())
		got := jar.Cookies(at("/sdk"))
		if len(got) != 1 || got[0].Value != login[0].Value {
			t.Errorf("after %s the /sdk request carries %v, want the login cookie", c.path, got)
		}
	}
}

// A one-use clone ticket is not a signed-in session.
func TestSmsCloneTicketIsNotASession(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	res, out := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<AcquireCloneTicket xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></AcquireCloneTicket>`), &http.Cookie{Name: "vmware_soap_session", Value: session})
	m := regexp.MustCompile(`<returnval>([^<]+)</returnval>`).FindSubmatch(out)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("clone ticket %d: %s", res.StatusCode, out)
	}
	res, out = postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(string(m[1]), smsAbout))
	if res.StatusCode != http.StatusInternalServerError {
		t.Errorf("clone ticket as session: status %d, want 500: %s", res.StatusCode, out)
	}
	// the session it was cloned from still works
	if res, out = postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(session, smsAbout)); res.StatusCode != http.StatusOK {
		t.Errorf("signed-in session: status %d: %s", res.StatusCode, out)
	}
	// and so does the session a redeemed ticket makes
	res, out = postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<CloneSession xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><cloneTicket>`+string(m[1])+`</cloneTicket></CloneSession>`))
	var cloned string
	for _, ck := range res.Cookies() {
		if ck.Name == "vmware_soap_session" {
			cloned = ck.Value
		}
	}
	if cloned == "" {
		t.Fatalf("CloneSession %d: %s", res.StatusCode, out)
	}
	if res, out = postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(cloned, smsAbout)); res.StatusCode != http.StatusOK {
		t.Errorf("cloned session: status %d: %s", res.StatusCode, out)
	}
}

// The session element counts only as a direct child of the SOAP Header.
func TestSmsSessionElementPlace(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	el := `<vcSessionCookie xmlns="urn:vim25">` + session + `</vcSessionCookie>`
	const open = `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/">`
	const close = `</soapenv:Envelope>`
	body := `<soapenv:Body>` + smsAbout + `</soapenv:Body>`
	cases := map[string]struct {
		doc  string
		want int
	}{
		"in the header":        {open + `<soapenv:Header>` + el + `</soapenv:Header>` + body + close, http.StatusOK},
		"beside other headers": {open + `<soapenv:Header><other xmlns="urn:x">1</other>` + el + `</soapenv:Header>` + body + close, http.StatusOK},
		"under the envelope":   {open + el + body + close, http.StatusInternalServerError},
		"in another block":     {open + `<soapenv:Header><other xmlns="urn:x">` + el + `</other></soapenv:Header>` + body + close, http.StatusInternalServerError},
		"second header":        {open + `<soapenv:Header/><soapenv:Header>` + el + `</soapenv:Header>` + body + close, http.StatusInternalServerError},
		"in the body":          {open + `<soapenv:Body>` + el + smsAbout + `</soapenv:Body>` + close, http.StatusNotFound},
	}
	for name, c := range cases {
		res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, []byte(c.doc))
		if res.StatusCode != c.want {
			t.Errorf("%s: status %d, want %d: %s", name, res.StatusCode, c.want, out)
		}
		if name == "second header" {
			doc := strings.Replace(c.doc, smsAbout, pbmQueryRequirement, 1)
			if res, out := postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, []byte(doc)); res.StatusCode != c.want {
				t.Errorf("pbm %s: status %d, want %d: %s", name, res.StatusCode, c.want, out)
			}
		}
	}
}

// The session header is found by its local name, in whatever namespace the
// client puts it (or none), on both services.
func TestStorageSessionHeaderAnyNamespace(t *testing.T) {
	e := startServices(t)
	session := sdkLogin(t, e.srv)
	forms := map[string]string{
		"urn:pbm":           `<vcSessionCookie xmlns="urn:pbm">` + session + `</vcSessionCookie>`,
		"no namespace":      `<vcSessionCookie>` + session + `</vcSessionCookie>`,
		"made-up namespace": `<vcSessionCookie xmlns="urn:made-up-ns">` + session + `</vcSessionCookie>`,
		"prefixed":          `<v:vcSessionCookie xmlns:v="urn:made-up-ns">` + session + `</v:vcSessionCookie>`,
		"default, quoted":   `<vcSessionCookie xmlns="urn:pbm">"` + session + `"</vcSessionCookie>`,
	}
	const open = `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header>`
	for name, el := range forms {
		for _, c := range []struct{ path, action, op string }{
			{"/sms/sdk", `"urn:sms/version1"`, smsAbout},
			{"/pbm", `"urn:pbm/version1"`, pbmQueryRequirement},
		} {
			doc := open + el + `</soapenv:Header><soapenv:Body>` + c.op + `</soapenv:Body></soapenv:Envelope>`
			if res, out := postTo(t, e.srv, c.path, c.action, []byte(doc)); res.StatusCode != http.StatusOK {
				t.Errorf("%s %s: status %d: %s", c.path, name, res.StatusCode, out)
			}
		}
	}
}
