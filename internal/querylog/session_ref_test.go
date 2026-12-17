package querylog

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A reference to an object of the session carries the session key. Neither
// the query log nor the debug log keeps it, in any spelling.
func TestSessionReferencesAreLoggedWithoutTheKey(t *testing.T) {
	ref := "session[" + tagCaller + "]made-up-collector"
	inner := `<obj type="PropertyCollector">` + ref + `</obj><pathSet>` + ref + `</pathSet><note>session&#91;` + tagCaller + `&#93;made-up-view</note>`
	request := func(inner, cookie string) *http.Request {
		r := httptest.NewRequest("POST", "/sdk", strings.NewReader(`<Envelope><Body><DestroyView><_this type="ContainerView">view-1</_this>`+inner+`</DestroyView></Body></Envelope>`))
		r.Header.Set("Cookie", `vmware_soap_session="`+cookie+`"`)
		return r
	}
	got, line := logged(t, nothing, request(inner, tagCaller))
	noLeak(t, line, tagCaller)
	if body, _ := got["request"].(string); !strings.Contains(body, "session[redacted]made-up-collector") || !strings.Contains(body, "made-up-view") {
		t.Fatalf("the reference did not stay readable: %s", line)
	}
	// with no cookie to compare with, the reference still loses its key
	if body := Redact([]byte(strings.Replace(soap(1), "<prop>", "<obj>"+ref+"</obj><prop>", 1))); strings.Contains(body, tagCaller) || !strings.Contains(body, "session[redacted]made-up-collector") {
		t.Fatalf("Redact kept the key: %s", body)
	}
	// a short cookie is not taken for a key, and the body is left alone
	if got, _ := logged(t, nothing, request("<a>abc</a>", "a")); !strings.Contains(got["request"].(string), "<a>abc</a>") {
		t.Fatalf("a one-letter cookie changed the body: %v", got["request"])
	}

	c, out := debugCapture(t, Settings{Debug: true})
	r := httptest.NewRequest("POST", "/sdk", strings.NewReader(sdkBody("AcquireCloneTicket", `<obj>`+ref+`</obj>`)))
	r.Header.Set("Cookie", `vmware_soap_session="`+tagCaller+`"`)
	c.Wrap(http.HandlerFunc(nothing)).ServeHTTP(httptest.NewRecorder(), r)
	if !bytes.Contains(out.Bytes(), []byte("AcquireCloneTicket")) {
		t.Fatalf("the debug log has no line: %s", out)
	}
	noLeak(t, out.String(), tagCaller)
}
