package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

// captured is a controller behind a full capture, with one signed-in tool
// and that tool's session key.
func captured(t *testing.T, stdout *bytes.Buffer) (*Controller, *querylog.Capture, *apiClient, string) {
	t.Helper()
	settings := querylog.Settings{Full: true, Unanswered: true}
	var capture *querylog.Capture
	var err error
	if stdout != nil {
		settings.Stdout = true
		capture, err = querylog.NewCapture(t.TempDir(), "", settings, stdout, 0, querylog.Limits{})
	} else {
		capture, err = querylog.NewCapture(t.TempDir(), "", settings, nil, 0, querylog.Limits{})
	}
	if err != nil {
		t.Fatal(err)
	}
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-user", nil, map[string]any{"name": "tool-1@vsphere.local", "pw": "made-up-pw-1", "role": "full"})
	c.Capture = capture
	tool := toolOn(t, httptest.NewServer(capture.Wrap(c)), "tool-a/1")
	code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<Login xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><userName>tool-1@vsphere.local</userName><password>made-up-pw-1</password></Login>`))
	m := regexp.MustCompile(`<key>([^<]+)</key>`).FindStringSubmatch(body)
	if code != http.StatusOK || m == nil {
		t.Fatalf("login %d: %s", code, body)
	}
	return c, capture, tool, m[1]
}

// everything the capture holds of the requests so far: the full log's
// download, both in-memory lists, and every call's detail on the Requests
// screen.
func everythingCaptured(t *testing.T, c *Controller, capture *querylog.Capture) string {
	t.Helper()
	var all bytes.Buffer
	for _, unanswered := range []bool{false, true} {
		if err := capture.WriteJSONL(&all, unanswered); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(capture.Records(unanswered))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(b)
	}
	// every call as the activity log holds it, and its text on the screen
	for _, call := range c.Log.All() {
		sent, err := c.RequestBody(call.Seq)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []any{call, sent} {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			all.Write(b)
		}
	}
	return all.String()
}

// A reference to an object of the session (a child property collector, a
// view) is written "session[<key>]<id>", and the key is the session cookie.
// Requests that name such an object are captured without the key.
func TestCaptureKeepsNoSessionKeyOfSessionObjects(t *testing.T) {
	c, capture, tool, key := captured(t, nil)
	ref := func(body, typ string) string {
		m := regexp.MustCompile(`type="` + typ + `"[^>]*>(session\[[^<]+)<`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no %s of the session in: %s", typ, body)
		}
		return m[1]
	}
	_, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<CreatePropertyCollector xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this></CreatePropertyCollector>`))
	collector := ref(body, "PropertyCollector")
	if !strings.Contains(collector, key) {
		t.Fatalf("the collector %q does not carry the session key; the test proves nothing", collector)
	}
	_, body = tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<CreateContainerView xmlns="urn:vim25"><_this type="ViewManager">ViewManager</_this><container type="Folder">group-d1</container><type>VirtualMachine</type><recursive>true</recursive></CreateContainerView>`))
	view := ref(body, "ContainerView")
	wait := `<WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">%s</_this><version></version><options><maxWaitSeconds>0</maxWaitSeconds></options></WaitForUpdatesEx>`
	if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, fmt.Sprintf(wait, collector))); code != http.StatusOK {
		t.Fatalf("WaitForUpdatesEx %d: %s", code, body)
	}
	// the same reference with its brackets written as character references,
	// which the simulator reads as the same object
	escaped := strings.NewReplacer("[", "&#91;", "]", "&#93;").Replace(collector)
	if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, fmt.Sprintf(wait, escaped))); code != http.StatusOK {
		t.Fatalf("WaitForUpdatesEx, escaped %d: %s", code, body)
	}
	// ... and with a letter of the key written that way too, or the key cut
	// in two by a comment: no search for the key finds it in what was sent
	half := strings.Index(collector, key) + len(key)/2
	for name, spelled := range map[string]string{
		"character reference": strings.NewReplacer("[", "&#91;", "]", "&#93;").Replace(collector[:half]) + fmt.Sprintf("&#x%x;", collector[half]) + strings.NewReplacer("[", "&#91;", "]", "&#93;").Replace(collector[half+1:]),
		"comment":             collector[:half] + "<!-- -->" + collector[half:],
	} {
		if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, fmt.Sprintf(wait, spelled))); code != http.StatusOK {
			t.Fatalf("WaitForUpdatesEx, %s %d: %s", name, code, body)
		}
	}
	retrieve := `<RetrievePropertiesEx xmlns="urn:vim25"><_this type="PropertyCollector">%s</_this><specSet><propSet><type>ContainerView</type><pathSet>view</pathSet></propSet><objectSet><obj type="ContainerView">%s</obj></objectSet></specSet><options/></RetrievePropertiesEx>`
	if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, fmt.Sprintf(retrieve, collector, view))); code != http.StatusOK {
		t.Fatalf("RetrievePropertiesEx %d: %s", code, body)
	}
	// an object of the session that is gone: the fault names the reference
	tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<DestroyView xmlns="urn:vim25"><_this type="ContainerView">session[`+key+`]made-up-view</_this></DestroyView>`))

	got := everythingCaptured(t, c, capture)
	for _, part := range []string{key, key[:len(key)/2], key[len(key)/2+1:]} {
		if i := strings.Index(got, part); i >= 0 {
			t.Fatalf("the session key reached the capture: ...%s", strings.ReplaceAll(got[max(0, i-300):i], part, "<key>")+"<key>")
		}
	}
	// what the request asked is still there to read
	for _, want := range []string{"WaitForUpdatesEx", "maxWaitSeconds", "DestroyView", `session[redacted]`, strings.TrimPrefix(view, "session["+key+"]")} {
		if !strings.Contains(got, want) {
			t.Fatalf("the capture lost %q:\n%s", want, got)
		}
	}
}

// Values a tool may send a secret in are not captured: the elements whose
// names say so, the value of an option being set, and all the text of an
// operation the simulator does not know, whose elements it cannot judge.
func TestCaptureMasksOptionValuesAndUnknownOperations(t *testing.T) {
	var stdout bytes.Buffer
	c, capture, tool, _ := captured(t, &stdout)
	secrets := map[string]string{}
	secret := func(name string) string {
		secrets[name] = "MARKER-" + strings.ToUpper(name) + "-0001"
		return secrets[name]
	}
	known := `<RetrieveServiceContent xmlns="urn:vim25"><_this type="ServiceInstance">ServiceInstance</_this>` +
		`<pwd>` + secret("pwd") + `</pwd><bindPass>` + secret("pass") + `</bindPass><apiKey>` + secret("key") + `</apiKey><proxyAuth>` + secret("auth") + `</proxyAuth>` +
		`<spec><extraConfig><key>guestinfo.made-up</key><value xsi:type="xsd:string">` + secret("extraConfig") + `</value></extraConfig></spec>` +
		`<option><key>made.up.option</key></option></RetrieveServiceContent>`
	if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, known)); code != http.StatusOK {
		t.Fatalf("RetrieveServiceContent %d: %s", code, body)
	}
	tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<UpdateOptions xmlns="urn:vim25"><_this type="OptionManager">VpxSettings</_this><changedValue><key>config.made.up.option</key><value xsi:type="xsd:string">`+secret("option")+`</value></changedValue></UpdateOptions>`))
	unknown := `<MadeUpOperation xmlns="urn:vim25"><_this type="` + secret("type") + `">group-d1</_this><note kind="` + secret("attribute") + `">` + secret("text") + `</note><pathSet>` + secret("pathSet") + `</pathSet><inner><leaf>` + secret("leaf") + `</leaf></inner></MadeUpOperation>`
	for _, path := range []string{"/sdk", "/vsanHealth"} {
		if code, body := tool.do(http.MethodPost, path, fmt.Sprintf(soapEnv, unknown)); code != http.StatusInternalServerError || !strings.Contains(body, "InvalidRequest") {
			t.Fatalf("%s answered an operation nobody knows with %d: %s", path, code, body)
		}
	}

	got := everythingCaptured(t, c, capture) + stdout.String()
	for name, s := range secrets {
		if i := strings.Index(got, s); i >= 0 {
			t.Errorf("the %s secret reached the capture: ...%s", name, got[max(0, i-200):i+len(s)])
		}
	}
	// what was asked is still there to read: the names of the options and
	// the shape of the operation nobody knows
	for _, want := range []string{"config.made.up.option", "guestinfo.made-up", "made.up.option", "MadeUpOperation", "<note>", "<leaf>"} {
		if !strings.Contains(strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(got), want) {
			t.Errorf("the capture lost %q", want)
		}
	}
	if t.Failed() {
		t.Logf("captured:\n%.6000s", got)
	}
}
