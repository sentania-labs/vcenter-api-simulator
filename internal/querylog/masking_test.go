package querylog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Names a credential can stand under, beyond the ones that say "password":
// their elements are redacted. The names key and extensionKey are not, nor
// a value that is not an option's.
func TestRedactMasksMoreCredentialNames(t *testing.T) {
	wrap := func(op, inner string) string {
		return `<Envelope><Body><` + op + `><_this type="Folder">group-d1</_this>` + inner + `</` + op + `></Body></Envelope>`
	}
	for _, name := range []string{"pwd", "Pwd", "bindPass", "passphrase", "apiKey", "keyData", "proxyAuth", "authData"} {
		got := Redact([]byte(wrap("CreateThing", `<`+name+`>MARKER-0001</`+name+`><name>thing-1</name>`)))
		if strings.Contains(got, "MARKER") || !strings.Contains(got, "<redacted/><name>thing-1</name>") {
			t.Errorf("<%s>: %s", name, got)
		}
	}
	for _, kept := range []string{
		wrap("QueryOptions", `<name>config.made.up</name>`),
		wrap("FindExtension", `<extensionKey>com.example.made-up</extensionKey>`),
		wrap("ReconfigVM_Task", `<spec><deviceChange><device><key>2000</key></device></deviceChange></spec>`),
		wrap("QueryPerf", `<querySpec><metricId><counterId>6</counterId></metricId><value>12</value></querySpec>`),
	} {
		if got := Redact([]byte(kept)); got != kept {
			t.Errorf("changed a request with nothing to hide:\n%s\n%s", kept, got)
		}
	}
	if _, _, props, _ := inspect([]byte(wrap("FindExtension", `<extensionKey>com.example.made-up</extensionKey>`)), ""); len(props) != 1 || props[0] != "com.example.made-up" {
		t.Errorf("the extension asked for is no longer recorded: %v", props)
	}
	// the value of an option being set goes, its name stays
	for _, body := range []string{
		wrap("UpdateOptions", `<changedValue><key>config.made.up</key><value xsi:type="xsd:string">MARKER-0001</value></changedValue>`),
		wrap("ReconfigVM_Task", `<spec><extraConfig><key>config.made.up</key><value>MARKER-0001</value></extraConfig><annotation>kept-text</annotation></spec>`),
	} {
		got := Redact([]byte(body))
		if strings.Contains(got, "MARKER") || !strings.Contains(got, "<key>config.made.up</key><redacted/>") {
			t.Errorf("option value: %s", got)
		}
		if strings.Contains(body, "kept-text") && !strings.Contains(got, "kept-text") {
			t.Errorf("text after the extra configuration was lost: %s", got)
		}
	}
	// an operation about keys keeps none of its body
	if got := Redact([]byte(wrap("AddKey", `<key><keyId>made-up</keyId><keyData>MARKER-0001</keyData></key>`))); got != "" {
		t.Errorf("AddKey: %s", got)
	}
}

// Of an operation the simulator does not know only the elements are
// logged: no text, no attribute, no property list, and not the type the
// request names its object with, which is an attribute like any other.
func TestUnrecognisedRequestsKeepOnlyTheirShape(t *testing.T) {
	body := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header><note>MARKER-HEADER</note></soapenv:Header><soapenv:Body>` +
		`<MadeUpOperation xmlns="urn:vim25"><_this type="MARKER-TYPE">group-d1</_this><note kind="MARKER-ATTR">MARKER-TEXT</note><pathSet>MARKER-PROP</pathSet><empty/><![CDATA[MARKER-CDATA]]><!-- MARKER-COMMENT --></MadeUpOperation></soapenv:Body></soapenv:Envelope>`
	const shape = `<soapenv:Envelope><redacted></redacted><soapenv:Body><MadeUpOperation><_this></_this><note></note><pathSet></pathSet><empty></empty></MadeUpOperation></soapenv:Body></soapenv:Envelope>`
	fault := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<Envelope><Body><Fault><detail><` + name + `Fault/></detail></Fault></Body></Envelope>`))
		}
	}
	for name, handler := range map[string]http.Handler{"InvalidRequest": fault("InvalidRequest"), "MethodNotFound": fault("MethodNotFound")} {
		got, line := logged(t, handler.ServeHTTP, httptest.NewRequest("POST", "/sdk", strings.NewReader(body)))
		if strings.Contains(line, "MARKER") {
			t.Errorf("%s: text was logged: %s", name, line)
		}
		if got["request"] != shape || got["operation"] != "MadeUpOperation" || got["objectType"] != nil || got["properties"] != nil {
			t.Errorf("%s: %s", name, line)
		}
	}
	// a request that was answered, refused for another reason, or sent to a
	// path that is not served keeps its text
	for name, handler := range map[string]http.Handler{"answered": http.HandlerFunc(nothing), "no such path": http.NotFoundHandler(), "InvalidProperty": fault("InvalidProperty"), "NotAuthenticated": fault("NotAuthenticated")} {
		got, line := logged(t, handler.ServeHTTP, httptest.NewRequest("POST", "/sdk", strings.NewReader(body)))
		if request, _ := got["request"].(string); !strings.Contains(request, "MARKER-TEXT") || !strings.Contains(line, `"properties":["MARKER-PROP"]`) || got["objectType"] != "MARKER-TYPE" {
			t.Errorf("%s: the text of a known operation was dropped: %s", name, line)
		}
	}
	// a body cut off in the middle gives the shape as far as it reads
	if got := Shape(`<a><b x="1">text</b><c>te`); got != `<a><b></b><c>` {
		t.Errorf("cut body: %s", got)
	}
}
