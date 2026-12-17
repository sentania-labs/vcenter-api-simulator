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

// One session followed through the query log by its tag: created by Login,
// used, used on /pbm, ended by another session's TerminateSession, then
// refused. No session id reaches the log.
func TestQueryLogFollowsASessionByTag(t *testing.T) {
	capture, err := querylog.NewCapture(t.TempDir(), "", querylog.Settings{Full: true}, nil, 0, querylog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-user", nil, map[string]any{"name": "tool-1@vsphere.local", "pw": "made-up-pw-1", "role": "full"})
	c.Capture = capture
	srv := httptest.NewServer(capture.Wrap(c))
	a := toolOn(t, srv, "tool-a/1")
	b := toolOn(t, srv, "tool-b/1")
	keyRe := regexp.MustCompile(`<key>([^<]+)</key>`)
	login := func(tool *apiClient) string {
		code, body := tool.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<Login xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><userName>tool-1@vsphere.local</userName><password>made-up-pw-1</password></Login>`))
		m := keyRe.FindStringSubmatch(body)
		if code != http.StatusOK || m == nil {
			t.Fatalf("login %d: %s", code, body)
		}
		return m[1]
	}
	keyA, keyB := login(a), login(b)
	now := fmt.Sprintf(soapEnv, `<CurrentTime xmlns="urn:vim25"><_this type="ServiceInstance">ServiceInstance</_this></CurrentTime>`)
	a.do(http.MethodPost, "/sdk", now)
	a.do(http.MethodPost, "/pbm", `<soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Header><vcSessionCookie>`+keyA+`</vcSessionCookie></soapenv:Header><soapenv:Body><PbmRetrieveServiceContent xmlns="urn:pbm"><_this type="PbmServiceInstance">ServiceInstance</_this></PbmRetrieveServiceContent></soapenv:Body></soapenv:Envelope>`)
	if code, body := b.do(http.MethodPost, "/sdk", fmt.Sprintf(soapEnv, `<TerminateSession xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this><sessionId>`+keyA+`</sessionId></TerminateSession>`)); code != http.StatusOK {
		t.Fatalf("TerminateSession %d: %s", code, body)
	}
	if code, _ := a.do(http.MethodPost, "/sdk", now); code != http.StatusInternalServerError {
		t.Fatalf("A after termination answered %d", code)
	}
	var log bytes.Buffer
	if err := capture.WriteJSONL(&log, false); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{keyA, keyB} {
		if strings.Contains(log.String(), key) {
			t.Fatalf("session id reached the log: %s", log.String())
		}
	}
	type line struct {
		Path, Operation, Fault string
		SessionTag             *string
		TerminatedTags         []string
	}
	var lines []line
	for _, l := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		var r line
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		if r.SessionTag == nil {
			t.Fatalf("no sessionTag on %s %s", r.Path, r.Operation)
		}
		lines = append(lines, r)
	}
	if len(lines) != 6 {
		t.Fatalf("%d lines, want 6: %s", len(lines), log.String())
	}
	tagA, tagB := *lines[0].SessionTag, *lines[1].SessionTag
	if len(tagA) != 8 || len(tagB) != 8 || tagA == tagB {
		t.Fatalf("login tags %q %q", tagA, tagB)
	}
	want := []string{tagA, tagB, tagA, tagA, tagB, tagA}
	for i, l := range lines {
		if *l.SessionTag != want[i] {
			t.Fatalf("line %d (%s %s): tag %q, want %q", i, l.Path, l.Operation, *l.SessionTag, want[i])
		}
	}
	if fmt.Sprint(lines[4].TerminatedTags) != fmt.Sprint([]string{tagA}) || lines[5].Fault != "NotAuthenticated" {
		t.Fatalf("terminate %v, last fault %q", lines[4].TerminatedTags, lines[5].Fault)
	}
}
