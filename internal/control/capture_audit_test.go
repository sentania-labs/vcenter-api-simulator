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
	retrieve := `<RetrievePropertiesEx xmlns="urn:vim25"><_this type="PropertyCollector">%s</_this><specSet><propSet><type>ContainerView</type><pathSet>view</pathSet></propSet><objectSet><obj type="ContainerView">%s</obj></objectSet></specSet><options/></RetrievePropertiesEx>`
	if code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, fmt.Sprintf(retrieve, collector, view))); code != http.StatusOK {
		t.Fatalf("RetrievePropertiesEx %d: %s", code, body)
	}
	// an object of the session that is gone: the fault names the reference
	tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<DestroyView xmlns="urn:vim25"><_this type="ContainerView">session[`+key+`]made-up-view</_this></DestroyView>`))

	got := everythingCaptured(t, c, capture)
	if i := strings.Index(got, key); i >= 0 {
		t.Fatalf("the session key reached the capture: ...%s", strings.ReplaceAll(got[max(0, i-300):i], key, "<key>")+"<key>")
	}
	// what the request asked is still there to read
	for _, want := range []string{"WaitForUpdatesEx", "maxWaitSeconds", "DestroyView", `session[redacted]`, strings.TrimPrefix(view, "session["+key+"]")} {
		if !strings.Contains(got, want) {
			t.Fatalf("the capture lost %q:\n%s", want, got)
		}
	}
}
