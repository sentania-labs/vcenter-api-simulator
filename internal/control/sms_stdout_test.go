package control

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
)

// The storage monitoring availability check is answered on purpose with a
// not-authenticated fault, so the line the pod writes to stdout must not call
// it unanswered. A request nothing answers still prints.
func TestSmsRefusalIsNotPrintedAsUnanswered(t *testing.T) {
	var out bytes.Buffer
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Unanswered: true, Stdout: true}, &out, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	c := newCtl(t, small(t), "", "t")
	c.Capture = capture
	tool := toolOn(t, httptest.NewServer(capture.Wrap(c)), "collector/2.0")
	about := `<QueryAboutInfo xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryAboutInfo>`
	if code, body := tool.do(http.MethodPost, "/sms/sdk", fmt.Sprintf(soapEnv, about)); code != http.StatusInternalServerError || !strings.Contains(body, "NotAuthenticated") {
		t.Fatalf("answer %d: %s", code, body)
	}
	if strings.Contains(out.String(), `"unanswered":true`) {
		t.Fatalf("an answered fault printed as unanswered: %s", out.String())
	}
	tool.do(http.MethodPost, "/sms/sdk", fmt.Sprintf(soapEnv, `<QueryStorageManager xmlns="urn:sms"><_this type="SmsServiceInstance">ServiceInstance</_this></QueryStorageManager>`))
	if !strings.Contains(out.String(), `"unanswered":true`) {
		t.Fatalf("a request nothing answers did not print: %q", out.String())
	}
}
