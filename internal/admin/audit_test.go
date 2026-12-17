package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

// authAt is a console's sign-in routes, called from a chosen address.
func authAt(t *testing.T, a *consoleAuth) func(from, path, password string) int {
	t.Helper()
	h := a.protectConsole(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	return func(from, path, password string) int {
		data, _ := json.Marshal(map[string]string{"password": password})
		r := httptest.NewRequest("POST", "http://localhost"+path, strings.NewReader(string(data)))
		r.RemoteAddr = from + ":40000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
}

// Wrong passwords are counted against the address they came from: a client
// that keeps guessing is told to wait, and the operator still signs in.
func TestWrongPasswordsLockOutOnlyTheirSender(t *testing.T) {
	password := testPassword()
	a, err := newConsoleAuth(t.TempDir(), password)
	if err != nil {
		t.Fatal(err)
	}
	post := authAt(t, a)
	for i := 0; i < perClientFailures; i++ {
		if code := post("192.0.2.66", "/api/auth/login", "a wrong guess"); code != http.StatusUnauthorized {
			t.Fatalf("guess %d: %d", i, code)
		}
	}
	if code := post("192.0.2.66", "/api/auth/login", password); code != http.StatusTooManyRequests {
		t.Fatalf("the guesser was not told to wait: %d", code)
	}
	if code := post("192.0.2.7", "/api/auth/login", password); code != http.StatusNoContent {
		t.Fatalf("the operator was locked out with the guesser: %d", code)
	}
	// a right password clears the sender's own count, nobody else's
	for i := 0; i < perClientFailures-1; i++ {
		post("192.0.2.7", "/api/auth/login", "a slip")
	}
	if code := post("192.0.2.7", "/api/auth/login", password); code != http.StatusNoContent {
		t.Fatalf("under the limit: %d", code)
	}
	if code := post("192.0.2.7", "/api/auth/login", "a slip"); code != http.StatusUnauthorized {
		t.Fatalf("count not cleared: %d", code)
	}
	if code := post("192.0.2.66", "/api/auth/login", password); code != http.StatusTooManyRequests {
		t.Fatalf("the guesser's count was cleared by someone else: %d", code)
	}
	now := time.Now()
	a.now = func() time.Time { return now.Add(time.Minute + time.Second) }
	if code := post("192.0.2.66", "/api/auth/login", password); code != http.StatusNoContent {
		t.Fatalf("after a minute: %d", code)
	}
}

// Guessing from many addresses is still held to a ceiling for everyone.
func TestWrongPasswordsHaveACeilingForEveryone(t *testing.T) {
	a, err := newConsoleAuth(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	// counted without the cost of checking a password
	now := time.Now()
	for i := 0; i < allFailures; i++ {
		a.failed(fmt.Sprintf("198.51.100.%d", i), now)
	}
	if !a.limited("192.0.2.7", now) {
		t.Fatal("no ceiling")
	}
	if n := len(a.failures); n != allFailures {
		t.Fatalf("%d senders kept", n)
	}
	if a.limited("192.0.2.7", now.Add(time.Minute)) || len(a.failures) != 0 {
		t.Fatalf("not forgotten after a minute: %d kept", len(a.failures))
	}
}

// Claiming a console that is already claimed is refused before any work is
// done on the password. A password too long to hash shows it: hashing
// would answer 400.
func TestClaimOfAClaimedConsoleDoesNoHashing(t *testing.T) {
	a, err := newConsoleAuth(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	post := authAt(t, a)
	tooLong := strings.Repeat("x", 80)
	if code := post("192.0.2.7", "/api/auth/claim", tooLong); code != http.StatusBadRequest {
		t.Fatalf("unclaimed, too long: %d", code)
	}
	if code := post("192.0.2.7", "/api/auth/claim", testPassword()); code != http.StatusNoContent {
		t.Fatalf("claim: %d", code)
	}
	for _, pw := range []string{tooLong, testPassword(), "short"} {
		if code := post("192.0.2.66", "/api/auth/claim", pw); code != http.StatusConflict {
			t.Fatalf("claimed: %d", code)
		}
	}
	if len(a.failures) != 0 {
		t.Fatal("a refused claim was counted as a wrong password")
	}
}
