package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// A request body is one JSON value and nothing after it: text after the
// value is refused, and nothing is changed.
func TestBodyWithTextAfterTheJSONIsRefused(t *testing.T) {
	srv, c := newAdmin(t)
	c.SetPaused(true)
	for _, body := range []string{`{"paused":false} trailing`, `{"paused":false}{"paused":false}`, `{"paused":false}]`} {
		code, b := do(t, "POST", srv.URL+"/api/pause", "application/json", body, nil)
		if code != http.StatusUnprocessableEntity || !c.Paused() {
			t.Fatalf("%q: %d %s, paused %v", body, code, b, c.Paused())
		}
	}
	// white space after the value is not text
	if code, b := do(t, "POST", srv.URL+"/api/pause", "application/json", "{\"paused\":false}\n ", nil); code != 200 || c.Paused() {
		t.Fatalf("a plain body: %d %s", code, b)
	}
}

// The same submission sent twice, at once or as a retry, is made once: the
// second answer is the first one again.
func TestTaskSubmissionIsMadeOnce(t *testing.T) {
	srv, c := newAdmin(t)
	hosts := func() int { return c.Clusters().Hosts }
	before := hosts()
	body := func(sub string) string {
		return `{"submission":"` + sub + `","params":{"cluster":"dc-01/cluster-03","n":2}}`
	}
	var wg sync.WaitGroup
	answers := make([]string, 4)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, b := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", body("retry-1"), nil)
			if code != 200 || !strings.Contains(string(b), `"outcome"`) {
				t.Errorf("submission %d: %d %s", i, code, b)
			}
			answers[i] = string(b)
		}()
	}
	wg.Wait()
	if got := hosts() - before; got != 2 {
		t.Fatalf("one submission of 2 hosts added %d", got)
	}
	for _, a := range answers[1:] {
		if a != answers[0] {
			t.Fatalf("the answers differ:\n%s\n%s", answers[0], a)
		}
	}
	// another submission, and one without a name, are changes of their own
	for _, b := range []string{body("retry-2"), `{"params":{"cluster":"dc-01/cluster-03","n":2}}`} {
		if code, out := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", b, nil); code != 200 {
			t.Fatalf("%d %s", code, out)
		}
	}
	if got := hosts() - before; got != 6 {
		t.Fatalf("three submissions of 2 hosts added %d", got)
	}
	// an answer that changed nothing is not kept: the corrected form goes
	// through under the same name
	code, out := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", `{"submission":"retry-3","params":{"cluster":"dc-01/cluster-03","n":0}}`, nil)
	var r map[string]any
	_ = json.Unmarshal(out, &r)
	if code != 200 || r["errors"] == nil {
		t.Fatalf("wrong value: %d %s", code, out)
	}
	if code, out = do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", body("retry-3"), nil); code != 200 || !strings.Contains(string(out), `"outcome"`) {
		t.Fatalf("corrected: %d %s", code, out)
	}
	if got := hosts() - before; got != 8 {
		t.Fatalf("four submissions of 2 hosts added %d", got)
	}
	if code, out = do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", body(strings.Repeat("x", 300)), nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("an overlong name: %d %s", code, out)
	}
}
