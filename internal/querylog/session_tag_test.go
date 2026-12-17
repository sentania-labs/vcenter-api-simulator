package querylog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Made-up session ids: none of them may reach a log line.
const (
	tagCaller  = "5a1d0c0e-made-up0-caller-000000000001"
	tagCreated = "5a1d0c0e-made-up0-create-000000000002"
	tagTarget1 = "5a1d0c0e-made-up0-target-000000000003"
	tagTarget2 = "5a1d0c0e-made-up0-target-000000000004"
)

var tagShape = regexp.MustCompile(`^[0-9a-f]{8}$`)

// logged serves one request through Wrap with handler and returns the
// line, decoded, and the raw line.
func logged(t *testing.T, handler http.HandlerFunc, req *http.Request) (map[string]any, string) {
	t.Helper()
	var log bytes.Buffer
	Wrap(handler, &log).ServeHTTP(httptest.NewRecorder(), req)
	var got map[string]any
	if err := json.Unmarshal(log.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, log.String()
}

func noLeak(t *testing.T, line string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if strings.Contains(line, id) || strings.Contains(line, id[len(id)-12:]) {
			t.Fatalf("session id %q reached the log: %s", id, line)
		}
	}
}

func sdkRequest(op, inner, cookie string) *http.Request {
	body := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><` + op + ` xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this>` + inner + `</` + op + `></soapenv:Body></soapenv:Envelope>`
	r := httptest.NewRequest("POST", "/sdk", strings.NewReader(body))
	if cookie != "" {
		r.Header.Set("Cookie", `vmware_soap_session="`+cookie+`"`)
	}
	return r
}

func nothing(http.ResponseWriter, *http.Request) {}

func TestSessionTagOfCaller(t *testing.T) {
	got, line := logged(t, nothing, sdkRequest("CurrentTime", "", tagCaller))
	tag, _ := got["sessionTag"].(string)
	if !tagShape.MatchString(tag) || tag != sessionTag(tagCaller) {
		t.Fatalf("sessionTag %q, want 8 hex characters of the caller's session", tag)
	}
	noLeak(t, line, tagCaller)
	other, _ := logged(t, nothing, sdkRequest("CurrentTime", "", tagCreated))
	if other["sessionTag"] == tag {
		t.Fatal("two sessions have the same tag")
	}
}

func TestSessionTagEmptyWithoutSession(t *testing.T) {
	got, _ := logged(t, nothing, sdkRequest("CurrentTime", "", ""))
	if tag, ok := got["sessionTag"]; !ok || tag != "" {
		t.Fatalf("sessionTag %v (present %v), want an empty tag", tag, ok)
	}
	r := sdkRequest("CurrentTime", "", "")
	r.Header.Set("Cookie", `vmware_soap_session=""`)
	got, _ = logged(t, nothing, r)
	if got["sessionTag"] != "" {
		t.Fatalf("empty cookie gave tag %v", got["sessionTag"])
	}
}

func TestSessionTagOnlyOnSessionPaths(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/session", nil)
	r.Header.Set("Cookie", "vmware_soap_session="+tagCaller)
	got, line := logged(t, nothing, r)
	if _, ok := got["sessionTag"]; ok {
		t.Fatalf("a request off /sdk, /pbm and /sms/sdk has a sessionTag: %s", line)
	}
	noLeak(t, line, tagCaller)
}

// A login is tagged with the session it creates, read from its answer.
func TestSessionTagOfLogin(t *testing.T) {
	created := func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "vmware_soap_session", Value: tagCreated, HttpOnly: true})
	}
	for _, op := range []string{"Login", "LoginByToken", "LoginExtensionByCertificate", "LoginExtensionBySubjectName"} {
		got, line := logged(t, created, sdkRequest(op, "<userName>someone</userName><password>pw</password>", tagCaller))
		if got["sessionTag"] != sessionTag(tagCreated) {
			t.Fatalf("%s: sessionTag %v, want the created session's", op, got["sessionTag"])
		}
		noLeak(t, line, tagCaller, tagCreated)
	}
	// a refused login creates no session
	got, _ := logged(t, nothing, sdkRequest("Login", "", ""))
	if got["sessionTag"] != "" {
		t.Fatalf("refused login tagged %v", got["sessionTag"])
	}
}

func TestSessionTagOfLogout(t *testing.T) {
	got, line := logged(t, nothing, sdkRequest("Logout", "", tagCaller))
	if got["sessionTag"] != sessionTag(tagCaller) {
		t.Fatalf("Logout tagged %v, want the ending session's", got["sessionTag"])
	}
	noLeak(t, line, tagCaller)
}

func TestTerminatedTags(t *testing.T) {
	inner := "<sessionId>" + tagTarget1 + "</sessionId><sessionId> " + tagTarget2 + " </sessionId><sessionId></sessionId>"
	got, line := logged(t, nothing, sdkRequest("TerminateSession", inner, tagCaller))
	want := []any{sessionTag(tagTarget1), sessionTag(" " + tagTarget2 + " "), ""}
	if fmt.Sprint(got["terminatedTags"]) != fmt.Sprint(want) || got["sessionTag"] != sessionTag(tagCaller) {
		t.Fatalf("terminatedTags %v sessionTag %v, want %v and the caller's", got["terminatedTags"], got["sessionTag"], want)
	}
	noLeak(t, line, tagCaller, tagTarget1, tagTarget2)

	var many strings.Builder
	for i := range 20 {
		fmt.Fprintf(&many, "<sessionId>5a1d0c0e-made-up0-target-%012d</sessionId>", i)
	}
	got, _ = logged(t, nothing, sdkRequest("TerminateSession", many.String(), tagCaller))
	if tags, _ := got["terminatedTags"].([]any); len(tags) != 16 {
		t.Fatalf("%d terminatedTags, want at most 16", len(tags))
	}
}

func storageRequest(path, header string) *http.Request {
	body := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header>` + header + `</soapenv:Header><soapenv:Body><PbmQueryProfile xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this></PbmQueryProfile></soapenv:Body></soapenv:Envelope>`
	return httptest.NewRequest("POST", path, strings.NewReader(body))
}

// /pbm and /sms/sdk carry the /sdk session id in the vcSessionCookie header
// element; its tag is the same as the /sdk tag of that session.
func TestSessionTagOfStorageHeader(t *testing.T) {
	for _, path := range []string{"/pbm", "/sms/sdk"} {
		for _, header := range []string{
			`<vcSessionCookie>` + tagCaller + `</vcSessionCookie>`,
			`<vcSessionCookie xmlns="urn:vim25"> "` + tagCaller + `" </vcSessionCookie>`,
			`<x:vcSessionCookie xmlns:x="urn:other">` + tagCaller + `</x:vcSessionCookie>`,
		} {
			got, line := logged(t, nothing, storageRequest(path, header))
			if got["sessionTag"] != sessionTag(tagCaller) {
				t.Fatalf("%s %s: sessionTag %v, want the /sdk session's", path, header, got["sessionTag"])
			}
			noLeak(t, line, tagCaller)
		}
		got, _ := logged(t, nothing, storageRequest(path, ""))
		if v, ok := got["sessionTag"]; !ok || v != "" {
			t.Fatalf("%s without vcSessionCookie: sessionTag %v (present %v), want empty", path, v, ok)
		}
	}
}

// The storage tag follows the storage session check: only the first
// envelope-level Header counts, and only in the SOAP envelope namespace.
func TestSessionTagOfStorageHeaderFollowsTheCheck(t *testing.T) {
	second := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header></soapenv:Header><soapenv:Header><vcSessionCookie>` + tagCaller + `</vcSessionCookie></soapenv:Header><soapenv:Body><PbmQueryProfile xmlns="urn:pbm"/></soapenv:Body></soapenv:Envelope>`
	otherNS := `<e:Envelope xmlns:e="urn:not-soap"><e:Header><vcSessionCookie>` + tagCaller + `</vcSessionCookie></e:Header><e:Body><PbmQueryProfile xmlns="urn:pbm"/></e:Body></e:Envelope>`
	for _, path := range []string{"/pbm", "/sms/sdk"} {
		for name, body := range map[string]string{"second Header": second, "other envelope namespace": otherNS} {
			got, line := logged(t, nothing, httptest.NewRequest("POST", path, strings.NewReader(body)))
			if got["sessionTag"] != "" {
				t.Fatalf("%s %s: sessionTag %v, want empty as the session check sees no session", path, name, got["sessionTag"])
			}
			noLeak(t, line, tagCaller)
		}
	}
}

// terminatedTags are the TerminateSession operation's own sessionId
// parameters, as the decoder reads them.
func TestTerminatedTagsOnlyTheOperationsParameters(t *testing.T) {
	terminate := func(header, inner string) *http.Request {
		body := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header>` + header + `</soapenv:Header><soapenv:Body><TerminateSession xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this>` + inner + `</TerminateSession></soapenv:Body></soapenv:Envelope>`
		r := httptest.NewRequest("POST", "/sdk", strings.NewReader(body))
		r.Header.Set("Cookie", "vmware_soap_session="+tagCaller)
		return r
	}
	actual := "<sessionId>" + tagTarget1 + "</sessionId>"
	var decoys strings.Builder
	for i := range 16 {
		fmt.Fprintf(&decoys, "<sessionId>5a1d0c0e-made-up0-decoy0-%012d</sessionId>", i)
	}
	for name, req := range map[string]*http.Request{
		"header decoy":   terminate("<sessionId>"+tagTarget2+"</sessionId>", actual),
		"sixteen decoys": terminate(decoys.String(), actual),
		"nested decoy":   terminate("", "<extra><sessionId>"+tagTarget2+"</sessionId></extra>"+actual),
	} {
		got, line := logged(t, nothing, req)
		if fmt.Sprint(got["terminatedTags"]) != fmt.Sprint([]any{sessionTag(tagTarget1)}) {
			t.Fatalf("%s: terminatedTags %v, want only the target's", name, got["terminatedTags"])
		}
		noLeak(t, line, tagTarget1, tagTarget2)
	}
	got, _ := logged(t, nothing, terminate("", "<sessionId> "+tagTarget1+" </sessionId>"))
	if fmt.Sprint(got["terminatedTags"]) != fmt.Sprint([]any{sessionTag(" " + tagTarget1 + " ")}) {
		t.Fatalf("padded id tagged %v, want the tag of the id as sent", got["terminatedTags"])
	}
}

// The key is made at start and never written: another key gives other tags,
// and the tag is not a piece of the id.
func TestSessionTagKeyed(t *testing.T) {
	a, b := newTagKey(), newTagKey()
	if tagWith(a, tagCaller) == tagWith(b, tagCaller) {
		t.Fatal("two keys gave the same tag")
	}
	if strings.Contains(tagCaller, sessionTag(tagCaller)) {
		t.Fatal("the tag is a piece of the id")
	}
	if sessionTag("") != "" {
		t.Fatal("an empty id has a tag")
	}
}

func TestDebugCaptureHasSessionTag(t *testing.T) {
	c, out := debugCapture(t, Settings{Debug: true})
	h := c.Wrap(http.HandlerFunc(nothing))
	h.ServeHTTP(httptest.NewRecorder(), sdkRequest("AcquireCloneTicket", "", tagCaller))
	line := out.String()
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatal(err)
	}
	if got["sessionTag"] != sessionTag(tagCaller) {
		t.Fatalf("request-capture sessionTag %v, want the caller's: %s", got["sessionTag"], line)
	}
	noLeak(t, line, tagCaller)

	out.Reset()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/ls/sdk", strings.NewReader(loginEnvelope)))
	if strings.Contains(out.String(), "sessionTag") {
		t.Fatalf("a /ls request-capture line has a sessionTag: %s", out.String())
	}
}
