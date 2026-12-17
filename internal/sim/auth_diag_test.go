package sim_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

type refusal struct {
	Event          string   `json:"event"`
	Path           string   `json:"path"`
	Operation      string   `json:"operation"`
	Reason         string   `json:"reason"`
	ValueLength    int      `json:"valueLength"`
	ValueQuoted    bool     `json:"valueQuoted"`
	HeaderElements []string `json:"headerElements"`
	Namespace      string   `json:"sessionElementNamespace"`
}

func refusals(t *testing.T, out *bytes.Buffer) []refusal {
	t.Helper()
	var got []refusal
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var r refusal
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not a JSON line: %v: %s", err, line)
		}
		got = append(got, r)
	}
	return got
}

func headerWith(inner string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header>` +
		inner + `</soapenv:Header><soapenv:Body>` + smsAbout + `</soapenv:Body></soapenv:Envelope>`)
}

// A refused storage call prints one stdout line that says why, without any
// value from the request.
func TestStorageAuthRefusedLine(t *testing.T) {
	var out bytes.Buffer
	defer sim.SetAuthDiagOutput(&out)()
	e := startServices(t)
	live := sdkLogin(t, e.srv)
	const secret = "made-up-secret-value-1234"

	res, body := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<AcquireCloneTicket xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></AcquireCloneTicket>`), &http.Cookie{Name: "vmware_soap_session", Value: live})
	m := regexp.MustCompile(`<returnval>([^<]+)</returnval>`).FindSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("clone ticket %d: %s", res.StatusCode, body)
	}
	cookie := func(v string) string { return `<vcSessionCookie xmlns="urn:vim25">` + v + `</vcSessionCookie>` }
	cases := []struct {
		name, path string
		body       []byte
		want       refusal
	}{
		{"no header", "/sms/sdk", smsEnvelope("", smsAbout), refusal{Reason: "no-header", Operation: "QueryAboutInfo"}},
		{"other element", "/sms/sdk", headerWith(`<other xmlns="urn:x">` + secret + `</other>`), refusal{Reason: "no-session-element", HeaderElements: []string{"other"}, Namespace: "none"}},
		{"secret element name", "/sms/sdk", headerWith(`<` + secret + ` xmlns="urn:x">1</` + secret + `><operationID xmlns="urn:x">1</operationID><s:Security xmlns:s="urn:` + secret + `">1</s:Security>`), refusal{Reason: "no-session-element", HeaderElements: []string{"other", "operationID", "Security"}, Namespace: "none"}},
		{"session element in another namespace", "/sms/sdk", headerWith(`<vcSessionCookie xmlns="urn:` + secret + `">` + secret + `</vcSessionCookie>`), refusal{Reason: "unknown-session", ValueLength: len(secret), HeaderElements: []string{"vcSessionCookie"}, Namespace: "other"}},
		{"clone ticket in another namespace", "/sms/sdk", headerWith(`<vcSessionCookie xmlns="urn:pbm">` + string(m[1]) + `</vcSessionCookie>`), refusal{Reason: "not-signed-in", ValueLength: len(m[1]), HeaderElements: []string{"vcSessionCookie"}, Namespace: "other"}},
		{"session element without namespace", "/sms/sdk", headerWith(`<vcSessionCookie>  </vcSessionCookie>`), refusal{Reason: "empty-value", HeaderElements: []string{"vcSessionCookie"}, Namespace: "other"}},
		{"empty", "/sms/sdk", headerWith(cookie("  ")), refusal{Reason: "empty-value", HeaderElements: []string{"vcSessionCookie"}}},
		{"unknown", "/sms/sdk", headerWith(cookie(secret)), refusal{Reason: "unknown-session", ValueLength: len(secret), HeaderElements: []string{"vcSessionCookie"}}},
		{"unknown quoted", "/sms/sdk", headerWith(cookie(`"` + secret + `"`)), refusal{Reason: "unknown-session", ValueLength: len(secret) + 2, ValueQuoted: true, HeaderElements: []string{"vcSessionCookie"}}},
		{"clone ticket", "/sms/sdk", headerWith(cookie(string(m[1]))), refusal{Reason: "not-signed-in", ValueLength: len(m[1]), HeaderElements: []string{"vcSessionCookie"}}},
		{"pbm", "/pbm", []byte(strings.Replace(string(headerWith(cookie(secret))), smsAbout, pbmQueryRequirement, 1)), refusal{Reason: "unknown-session", Operation: "PbmQueryProfile", ValueLength: len(secret), HeaderElements: []string{"vcSessionCookie"}}},
		{"pbm retrieve", "/pbm", []byte(strings.Replace(string(headerWith(cookie(secret))), smsAbout, pbmRetrieveProfiles("a"), 1)), refusal{Reason: "unknown-session", Operation: "PbmRetrieveContent", ValueLength: len(secret), HeaderElements: []string{"vcSessionCookie"}}},
	}
	for _, c := range cases {
		out.Reset()
		res, _ := postTo(t, e.srv, c.path, `"urn:sms/version1"`, c.body)
		if res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", c.name, res.StatusCode)
			continue
		}
		if strings.Contains(out.String(), secret) || strings.Contains(out.String(), string(m[1])) || strings.Contains(out.String(), live) {
			t.Errorf("%s: the line holds a value from the request: %s", c.name, out.String())
		}
		got := refusals(t, &out)
		if len(got) != 1 {
			t.Errorf("%s: %d lines, want 1: %s", c.name, len(got), out.String())
			continue
		}
		g := got[0]
		if g.Event != "storage-auth-refused" || g.Path != c.path {
			t.Errorf("%s: %+v", c.name, g)
		}
		if c.want.Operation != "" && g.Operation != c.want.Operation || g.Operation == "" {
			t.Errorf("%s: operation %q, want %q", c.name, g.Operation, c.want.Operation)
		}
		if g.Reason != c.want.Reason || g.ValueLength != c.want.ValueLength || g.ValueQuoted != c.want.ValueQuoted ||
			strings.Join(g.HeaderElements, ",") != strings.Join(c.want.HeaderElements, ",") || g.Namespace != wantNS(c.want) {
			t.Errorf("%s: got %+v, want %+v", c.name, g, c.want)
		}
	}

	// a session that has timed out
	e.sim.SetSessionTimeout(time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	out.Reset()
	postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(live, smsAbout))
	if got := refusals(t, &out); len(got) != 1 || got[0].Reason != "expired" || got[0].ValueLength != len(live) {
		t.Errorf("expired: %+v", got)
	}
	if strings.Contains(out.String(), live) {
		t.Errorf("the line holds the session id: %s", out.String())
	}
}

// An accepted call prints nothing.
func TestStorageAuthAcceptedPrintsNothing(t *testing.T) {
	var out bytes.Buffer
	defer sim.SetAuthDiagOutput(&out)()
	e := startServices(t)
	live := sdkLogin(t, e.srv)
	if res, _ := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(live, smsAbout)); res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	if out.Len() != 0 {
		t.Errorf("printed %q", out.String())
	}
}

// A client may copy the session id as the vmware_soap_session cookie carries
// it, in double quotes, or with white space around it. A live session is
// accepted either way; nothing else is.
func TestStorageSessionQuotedAndSpaced(t *testing.T) {
	e := startServices(t)
	live := sdkLogin(t, e.srv)
	res, body := postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<AcquireCloneTicket xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></AcquireCloneTicket>`), &http.Cookie{Name: "vmware_soap_session", Value: live})
	m := regexp.MustCompile(`<returnval>([^<]+)</returnval>`).FindSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("clone ticket %d: %s", res.StatusCode, body)
	}
	ticket := string(m[1])
	cases := []struct {
		name, session string
		want          int
	}{
		{"plain", live, http.StatusOK},
		{"quoted", `"` + live + `"`, http.StatusOK},
		{"quoted and spaced", "\n  \"" + live + "\"  \n", http.StatusOK},
		{"spaced", "  " + live + "\t", http.StatusOK},
		{"quoted clone ticket", `"` + ticket + `"`, http.StatusInternalServerError},
		{"quoted unknown", `"no-such-session"`, http.StatusInternalServerError},
		{"empty quotes", `""`, http.StatusInternalServerError},
		{"one quote at the start", `"` + live, http.StatusInternalServerError},
		{"one quote at the end", live + `"`, http.StatusInternalServerError},
		{"single quotes", `'` + live + `'`, http.StatusInternalServerError},
		{"space inside the quotes", `" ` + live + ` "`, http.StatusInternalServerError},
		{"doubled quotes", `""` + live + `""`, http.StatusInternalServerError},
	}
	for _, c := range cases {
		res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(c.session, smsAbout))
		if res.StatusCode != c.want {
			t.Errorf("sms, %s: status %d, want %d: %s", c.name, res.StatusCode, c.want, out)
		}
		res, out = postTo(t, e.srv, "/pbm", `"urn:pbm/version1"`, smsEnvelope(c.session, pbmQueryRequirement))
		if res.StatusCode != c.want {
			t.Errorf("pbm, %s: status %d, want %d: %s", c.name, res.StatusCode, c.want, out)
		}
	}
	// a session that was logged out stays refused, quoted or not
	postTo(t, e.srv, "/sdk", `"urn:vim25/8.0"`, soapEnvelope(`<Logout xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></Logout>`), &http.Cookie{Name: "vmware_soap_session", Value: live})
	for _, s := range []string{live, `"` + live + `"`} {
		if res, out := postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, smsEnvelope(s, smsAbout)); res.StatusCode != http.StatusInternalServerError {
			t.Errorf("logged out %q: status %d: %s", s, res.StatusCode, out)
		}
	}
}

func wantNS(r refusal) string {
	switch {
	case r.Namespace != "":
		return r.Namespace
	case len(r.HeaderElements) == 1 && r.HeaderElements[0] == "vcSessionCookie":
		return "vim25"
	}
	return "none"
}

func TestStorageAuthDiagCapsElements(t *testing.T) {
	var out bytes.Buffer
	defer sim.SetAuthDiagOutput(&out)()
	e := startServices(t)
	var inner string
	for i := 0; i < 20; i++ {
		inner += `<x xmlns="urn:x">1</x>`
	}
	postTo(t, e.srv, "/sms/sdk", `"urn:sms/version1"`, headerWith(inner))
	if got := refusals(t, &out); len(got) != 1 || len(got[0].HeaderElements) != 8 {
		t.Errorf("got %+v, want 8 elements", got)
	}
}
