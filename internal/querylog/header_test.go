package querylog

import (
	"strings"
	"testing"
)

const secretHeaderValue = "made-up-header-secret-value"

const headerEnvelope = `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header>` +
	`<vcSessionCookie xmlns="urn:vim25">` + secretHeaderValue + `</vcSessionCookie>` +
	`<x:trace xmlns:x="urn:made-up" id="` + secretHeaderValue + `"><x:inner>` + secretHeaderValue + `</x:inner></x:trace>` +
	`<empty xmlns="urn:made-up"/>` +
	`</soapenv:Header><soapenv:Body><PbmQueryProfile xmlns="urn:pbm"><_this type="PbmProfileProfileManager">ProfileManager</_this></PbmQueryProfile></soapenv:Body></soapenv:Envelope>`

func checkHeaderKept(t *testing.T, what, got string) {
	t.Helper()
	if strings.Contains(got, secretHeaderValue) {
		t.Fatalf("%s leaked a header value:\n%s", what, got)
	}
	if strings.Contains(got, "<redacted/>") {
		t.Fatalf("%s replaced the header whole:\n%s", what, got)
	}
	for _, keep := range []string{
		`<soapenv:Header>`, `</soapenv:Header>`,
		`<vcSessionCookie xmlns="urn:vim25">[scrubbed:vcSessionCookie len=`, `</vcSessionCookie>`,
		`<x:trace xmlns:x="urn:made-up">[scrubbed:trace len=`, `</x:trace>`,
		`<empty xmlns="urn:made-up"/>`, `<PbmQueryProfile xmlns="urn:pbm">`,
	} {
		if !strings.Contains(got, keep) {
			t.Fatalf("%s lost %q:\n%s", what, keep, got)
		}
	}
}

func TestRedactKeepsHeaderStructure(t *testing.T) {
	checkHeaderKept(t, "Redact", Redact([]byte(headerEnvelope)))
}

func TestScrubBodyKeepsHeaderStructure(t *testing.T) {
	checkHeaderKept(t, "ScrubBody", ScrubBody([]byte(headerEnvelope)))
}

func TestHeaderMaskFailsClosedWhenMalformed(t *testing.T) {
	bad := `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header><a>` + secretHeaderValue + `</a><b attr="`
	if got := ScrubBody([]byte(bad)); strings.Contains(got, secretHeaderValue) {
		t.Fatalf("leaked: %s", got)
	}
	if got := Redact([]byte(bad)); strings.Contains(got, secretHeaderValue) {
		t.Fatalf("leaked: %s", got)
	}
}
