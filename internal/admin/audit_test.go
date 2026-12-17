package admin

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/activity"
	"github.com/sentania/vcenter-api-simulator/internal/control"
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

// A submission's name belongs to the change it was first sent with. Other
// values under the same name are not answered with the first change's
// outcome as if they had been applied: they are refused, and nothing changes.
func TestSubmissionNameBelongsToOneChange(t *testing.T) {
	srv, c := newAdmin(t)
	before := c.Clusters().Hosts
	body := func(n int, extra string) string {
		return fmt.Sprintf(`{"submission":"press-1","params":{"cluster":"dc-01/cluster-03","n":%d}%s}`, n, extra)
	}
	code, first := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", body(2, ""), nil)
	if code != 200 || !strings.Contains(string(first), `"outcome"`) {
		t.Fatalf("first: %d %s", code, first)
	}
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	for _, b := range []string{body(3, ""), body(2, `,"at":"`+later+`"`)} {
		code, out := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", b, nil)
		if code != http.StatusUnprocessableEntity || strings.Contains(string(out), `"outcome"`) {
			t.Fatalf("other values under a used name: %d %s", code, out)
		}
	}
	if got := c.Clusters().Hosts - before; got != 2 {
		t.Fatalf("added %d hosts, want 2", got)
	}
	if n := len(c.Home().Scheduled); n != 0 {
		t.Fatalf("%d changes scheduled", n)
	}
	// the same change again, confirmed or not, is still the first answer
	for _, b := range []string{body(2, ""), body(2, `,"confirmed":true`)} {
		if code, out := do(t, "POST", srv.URL+"/api/task/add-hosts", "application/json", b, nil); code != 200 || string(out) != string(first) {
			t.Fatalf("the retry: %d %s", code, out)
		}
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

// logged runs f and returns what it wrote to the log.
func logged(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	f()
	return buf.String()
}

var claimCodeLine = regexp.MustCompile(`claim code: (\S+)`)

// A console that can be reached from other machines and has no password
// yet does not belong to whoever gets there first: claiming it takes the
// code the simulator printed to its log.
func TestExposedUnclaimedConsoleNeedsItsClaimCode(t *testing.T) {
	dir := t.TempDir()
	ctl, err := control.New(control.Options{Scenario: withUser(t), DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	serve := func(seed string, exposed bool) (*client, string) {
		var srv *httptest.Server
		out := logged(t, func() {
			h, err := ProtectedHandler(ctl, nil, dir, seed, false, exposed)
			if err != nil {
				t.Fatal(err)
			}
			srv = httptest.NewServer(h)
		})
		t.Cleanup(srv.Close)
		return &client{t: t, srv: srv}, out
	}
	password := testPassword()
	claim := func(cl *client, code string) int {
		b, _ := json.Marshal(map[string]string{"password": password, "code": code})
		status, _ := cl.call("POST", "/api/auth/claim", string(b))
		return status
	}

	cl, out := serve("", true)
	m := claimCodeLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no claim code in the log: %q", out)
	}
	code := m[1]
	if _, body := cl.call("GET", "/api/auth/status", ""); !strings.Contains(body, `"claimCode":true`) || strings.Contains(body, code) {
		t.Fatalf("status: %s", body)
	}
	for _, wrong := range []string{"", "AAAA-AAAA-AAAA-AAAA", code[:len(code)-1]} {
		if status := claim(cl, wrong); status != http.StatusForbidden {
			t.Fatalf("claimed with the code %q: %d", wrong, status)
		}
	}
	if _, body := cl.call("GET", "/api/auth/status", ""); !strings.Contains(body, `"claimed":false`) {
		t.Fatalf("claimed without the code: %s", body)
	}
	// typed as people type: lower case, a space at the end
	if status := claim(cl, strings.ToLower(code)+" "); status != http.StatusNoContent {
		t.Fatalf("the right code: %d", status)
	}
	if status, _ := cl.call("GET", "/api/home", ""); status != 200 {
		t.Fatalf("not signed in after the claim: %d", status)
	}

	// once claimed there is nothing to claim, so no code
	cl, out = serve("", true)
	if _, body := cl.call("GET", "/api/auth/status", ""); claimCodeLine.MatchString(out) || !strings.Contains(body, `"claimCode":false`) {
		t.Fatalf("a claimed console printed a code: %q %s", out, body)
	}
}

// No code is asked for when the deployment supplies the password, or when
// the console listens on this host only.
func TestClaimCodeOnlyWhenItIsNeeded(t *testing.T) {
	for _, tc := range []struct {
		name, seed string
		exposed    bool
	}{{"deployment password", testPassword(), true}, {"loopback", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, err := newConsoleAuth(dir, tc.seed)
			if err != nil {
				t.Fatal(err)
			}
			out := logged(t, func() {
				if tc.exposed {
					err = a.requireClaimCode()
				}
			})
			if err != nil || a.claimCode != "" || claimCodeLine.MatchString(out) {
				t.Fatalf("a code where none is needed: %q %v", out, err)
			}
			if tc.seed == "" {
				if code := authAt(t, a)("192.0.2.7", "/api/auth/claim", testPassword()); code != http.StatusNoContent {
					t.Fatalf("claim on loopback: %d", code)
				}
			}
		})
	}
}

// Every answer of the console tells the browser not to guess content types,
// not to send the address on, and to run and load only what the console
// itself serves. The page has no inline script for that policy to block.
func TestConsoleSecurityHeaders(t *testing.T) {
	srv, _ := newAdmin(t)
	for _, path := range []string{"/", "/js/app.js", "/api/home", "/api/requests/log.csv", "/claim", "/nowhere"} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		h := res.Header
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v", path, h)
		}
		csp := h.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: policy %q lacks %s", path, csp, want)
			}
		}
		for _, part := range strings.Split(csp, ";") {
			if f := strings.Fields(part); len(f) > 0 && (f[0] == "script-src" || f[0] == "default-src") && strings.Contains(part, "unsafe") {
				t.Errorf("%s: scripts are not held to the console's own: %q", path, csp)
			}
		}
	}
	for _, page := range []string{"ui/index.html", "ui/auth.html"} {
		b, err := uiFiles.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range regexp.MustCompile(`(?i)<script[^>]*>`).FindAllString(string(b), -1) {
			if !strings.Contains(tag, "src=") {
				t.Errorf("%s has an inline script, which the policy blocks: %s", page, tag)
			}
		}
	}
	// nor an inline event handler, in the pages or in the screens the
	// scripts draw (every submit is handled in app.js)
	handler := regexp.MustCompile(`(?i)\son[a-z]+\s*=\s*["'$\\]`)
	_ = fs.WalkDir(uiFiles, "ui", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(path, ".test.mjs") || strings.HasSuffix(path, ".css") {
			return err
		}
		b, _ := uiFiles.ReadFile(path)
		if m := handler.Find(b); m != nil {
			t.Errorf("%s has an inline event handler, which the policy blocks: %s", path, m)
		}
		return nil
	})
}

// Text a client chose (an operation name, a user name) cannot become a
// formula in the spreadsheet of requests: a cell that would start one is
// written as text.
func TestRequestSpreadsheetHoldsNoFormulas(t *testing.T) {
	for cell, want := range map[string]string{
		"=HYPERLINK(\"http://x.example\")": "'=HYPERLINK(\"http://x.example\")",
		"+1+1":                             "'+1+1", "-2+3": "'-2+3", "@SUM(A1)": "'@SUM(A1)", "\t=1": "'\t=1", "\r=1": "'\r=1",
		"administrator@vsphere.local": "administrator@vsphere.local", "RetrieveProperties": "RetrieveProperties", "": "", "a=b": "a=b", "12.5": "12.5",
	} {
		if got := csvCell(cell); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", cell, got, want)
		}
	}
	// end to end: a tool calls an operation whose name is a formula
	srv, c := newAdmin(t)
	c.Log.Add(activity.Call{Time: time.Now(), Surface: activity.SurfaceSDK, Method: "=cmd|' /C calc'!A0", Client: "192.0.2.66", Reason: activity.ReasonUnknown})
	_, b := do(t, "GET", srv.URL+"/api/requests/log.csv", "", "", nil)
	rows, err := csv.NewReader(strings.NewReader(string(b))).ReadAll()
	if err != nil || len(rows) < 2 {
		t.Fatalf("spreadsheet: %v\n%s", err, b)
	}
	for _, row := range rows[1:] {
		for _, cell := range row {
			if cell != "" && strings.ContainsRune("=+-@\t\r", rune(cell[0])) {
				t.Errorf("a cell a spreadsheet would run: %q in %q", cell, row)
			}
		}
	}
	if !strings.Contains(string(b), "'=cmd") {
		t.Errorf("the planted operation is not in the export, so the test proves nothing:\n%s", b)
	}
}
