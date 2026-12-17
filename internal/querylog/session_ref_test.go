package querylog

import (
	"bytes"
	"encoding/xml"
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

// spellings of one reference that an XML reader takes for the same text:
// character references for the brackets and for a letter of the key, and
// the key cut in two by a comment, a CDATA section or an element.
func spelledRefs(key, id string) map[string]string {
	half := len(key) / 2
	return map[string]string{
		"character references": "session&#91;" + key[:half] + "&#x" + strconvHex(key[half]) + ";" + key[half+1:] + "&#93;" + id,
		"first letter":         "session&#x5b;&#" + strconvDec(key[0]) + ";" + key[1:] + "]" + id,
		"comment":              "session[" + key[:half] + "<!-- -->" + key[half:] + "]" + id,
		"cdata":                "session[" + key[:half] + "<![CDATA[" + key[half:] + "]]>]" + id,
		"element":              "session[" + key[:half] + "<x/>" + key[half:] + "]" + id,
	}
}

func strconvHex(b byte) string {
	return string("0123456789abcdef"[b>>4]) + string("0123456789abcdef"[b&15])
}
func strconvDec(b byte) string {
	return string([]byte{'0' + b/100, '0' + b/10%10, '0' + b%10})
}

// readAsXML is what a reader of s gets: every element's text put together,
// and every attribute's value.
func readAsXML(t *testing.T, s string) string {
	t.Helper()
	d := xml.NewDecoder(strings.NewReader(s))
	d.Strict = false
	var out strings.Builder
	for {
		tok, err := d.RawToken()
		if err != nil {
			return out.String()
		}
		switch v := tok.(type) {
		case xml.CharData:
			out.Write(v)
		case xml.StartElement:
			for _, a := range v.Attr {
				out.WriteString(" " + a.Value + " ")
			}
		}
	}
}

// keyGone fails when text, as written or as an XML reader takes it, holds
// the key or a recognisable part of it.
func keyGone(t *testing.T, what, text, key string) {
	t.Helper()
	half := len(key) / 2
	for _, form := range []string{text, readAsXML(t, text)} {
		for _, part := range []string{key, key[:half], key[half+1:]} {
			if strings.Contains(form, part) {
				t.Fatalf("%s: the session key reached the log: %s", what, text)
			}
		}
	}
}

// A reference whose key is spelled so that no plain search finds it is the
// same reference to the simulator. It is logged without the key all the
// same: in the request, in the property list, in an attribute, in the debug
// log, and for a key of another session, which no cookie gives away.
func TestSessionReferencesSpelledAsXMLLoseTheKey(t *testing.T) {
	const other = "7c3e9f10-made-up0-other0-000000000002"
	request := func(inner, cookie string) *http.Request {
		r := httptest.NewRequest("POST", "/sdk", strings.NewReader(`<Envelope><Body><RetrievePropertiesEx><_this type="PropertyCollector">propertyCollector</_this>`+inner+`</RetrievePropertiesEx></Body></Envelope>`))
		if cookie != "" {
			r.Header.Set("Cookie", `vmware_soap_session="`+cookie+`"`)
		}
		return r
	}
	for _, key := range []string{tagCaller, other} {
		for name, ref := range spelledRefs(key, "made-up-collector") {
			what := name
			if key == other {
				what += ", another session's"
			}
			got, line := logged(t, nothing, request(`<obj type="PropertyCollector">`+ref+`</obj><propSet><pathSet>`+ref+`</pathSet></propSet>`, tagCaller))
			body, _ := got["request"].(string)
			keyGone(t, what, body, key)
			keyGone(t, what+" (line)", line, key)
			if !strings.Contains(body, "session[redacted]made-up-collector") {
				t.Fatalf("%s: the reference did not stay readable: %s", what, line)
			}
			if props, _ := got["properties"].([]any); len(props) != 1 || props[0] != "session[redacted]made-up-collector" {
				t.Fatalf("%s: the property is not the reference without its key: %s", what, line)
			}
			// the request text on its own, with no cookie to compare with
			keyGone(t, what+" (Redact)", Redact([]byte(`<Envelope><Body><Fetch><_this type="HostSystem">host-1</_this><obj>`+ref+`</obj></Fetch></Body></Envelope>`)), key)

			c, out := debugCapture(t, Settings{Debug: true})
			r := httptest.NewRequest("POST", "/sdk", strings.NewReader(sdkBody("AcquireCloneTicket", `<obj>`+ref+`</obj>`)))
			r.Header.Set("Cookie", `vmware_soap_session="`+tagCaller+`"`)
			c.Wrap(http.HandlerFunc(nothing)).ServeHTTP(httptest.NewRecorder(), r)
			for _, rec := range debugLines(t, out) {
				keyGone(t, what+" (debug log)", rec.Body, key)
			}
			if !strings.Contains(out.String(), "AcquireCloneTicket") {
				t.Fatalf("%s: the debug log has no line: %s", what, out)
			}
		}
	}
	// in an attribute
	got, line := logged(t, nothing, request(`<obj type="PropertyCollector" ref="session&#91;`+tagCaller[:9]+`&#x`+strconvHex(tagCaller[9])+`;`+tagCaller[10:]+`&#93;made-up-view">x</obj>`, tagCaller))
	body, _ := got["request"].(string)
	keyGone(t, "attribute", body, tagCaller)
	if !strings.Contains(body, `ref="session[redacted]made-up-view"`) || !strings.Contains(body, `type="PropertyCollector"`) {
		t.Fatalf("the attribute did not stay readable: %s", line)
	}
	// a body with nothing of a session in it is kept to the letter
	plain := `<Envelope><Body><Fetch><_this type="HostSystem">host-1</_this><!-- a &amp; b --><note a="1 &lt; 2">x &amp; y<![CDATA[ <z> ]]></note><prop>name</prop></Fetch></Body></Envelope>`
	if got := Redact([]byte(plain)); got != plain {
		t.Fatalf("changed a request with nothing to hide:\n%s\n%s", plain, got)
	}
}
