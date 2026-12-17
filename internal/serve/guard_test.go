package serve

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPIPath(t *testing.T) {
	for _, p := range []string{
		"/", "/sdk", "/sdk/", "/sdk/vimService", "/sdk/vimServiceVersions.xml", "/sdk/vimService.wsdl",
		"/vsanHealth", "/vsanHealth/vsanServiceVersions.xml", "/api", "/api/session", "/api/vcenter/vm",
		"/rest/com/vmware/cis/session", "/rest/vcenter/vm", "/stats", "/wcp", "/pbm", "/sms/sdk",
		"/lookupservice/sdk", "/ls/sdk", "/sso-adminserver/sdk/vsphere.local", "/sts/STSService/vsphere.local",
		"/sts/STSService", "/healthz", "/readyz",
	} {
		if !APIPath(p) {
			t.Errorf("%s is served by the simulator", p)
		}
	}
	for _, p := range []string{
		"", "sdk", "/folder", "/folder/x", "/nfc/x", "/guestFile", "/about", "/unknown", "/sdkx", "/api2",
		"/sdk/../folder", "/sdk/./x", "//sdk", "/sdk//x", "/SDK", "/vsan/", "/ui/",
	} {
		if APIPath(p) {
			t.Errorf("%q is not served", p)
		}
	}
}

type countingHandler struct{ calls atomic.Int32 }

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.calls.Add(1)
	data, err := Body(r)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	again, _ := io.ReadAll(r.Body)
	if !bytes.Equal(data, again) {
		http.Error(w, "body read twice differs", 500)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// endless is an unbounded body that costs no memory to produce.
type endless struct{ sent, limit int64 }

func (e *endless) Read(p []byte) (int, error) {
	if e.sent >= e.limit {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > e.limit-e.sent {
		n = e.limit - e.sent
	}
	for i := range p[:n] {
		p[i] = '<'
	}
	e.sent += n
	return int(n), nil
}

// Oversized and deeply nested bodies are refused quickly, before the
// handler sees them and with memory bounded by the limit, not the body.
func TestGuardRefusesOversizedAndDeepBodies(t *testing.T) {
	h := &countingHandler{}
	srv := httptest.NewServer(Guard(h))
	t.Cleanup(srv.Close)

	post := func(body io.Reader, length int64) (int, time.Duration) {
		t.Helper()
		r, _ := http.NewRequest(http.MethodPost, srv.URL+"/sdk", body)
		r.ContentLength = length
		start := time.Now()
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			// the server may close the connection while the client is still sending
			return http.StatusRequestEntityTooLarge, time.Since(start)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode, time.Since(start)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, length := range []int64{-1, 256 << 20} {
		status, took := post(&endless{limit: 256 << 20}, length)
		if status != http.StatusRequestEntityTooLarge || took > 10*time.Second {
			t.Errorf("a 256 MiB body (declared length %d): %d after %s, want 413 quickly", length, status, took)
		}
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8*MaxRequestBody {
		t.Errorf("refusing two 256 MiB bodies allocated %d MiB", grew>>20)
	}

	deep := strings.Repeat("<a>", 100_000) + strings.Repeat("</a>", 100_000)
	shallowEnough := strings.Repeat("<a>", MaxRequestDepth) + strings.Repeat("</a>", MaxRequestDepth)
	tooDeepByOne := strings.Repeat("<a>", MaxRequestDepth+1) + strings.Repeat("</a>", MaxRequestDepth+1)
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"100,000 nested elements":    {deep, 400},
		"unclosed nesting":           {strings.Repeat("<a>", 100_000), 400},
		"nested JSON":                {strings.Repeat("[", 100_000) + strings.Repeat("]", 100_000), 400},
		"one past the limit":         {tooDeepByOne, 400},
		"at the limit":               {shallowEnough, 200},
		"self-closing siblings":      {"<a>" + strings.Repeat("<b/>", 100_000) + "</a>", 200},
		"a body just under the size": {strings.Repeat("x", MaxRequestBody), 200},
	} {
		status, took := post(strings.NewReader(c.body), int64(len(c.body)))
		if status != c.want || took > 5*time.Second {
			t.Errorf("%s: %d after %s, want %d", name, status, took, c.want)
		}
	}
	if n := h.calls.Load(); n != 3 {
		t.Errorf("the handler saw %d requests, want only the 3 accepted ones", n)
	}

	// every captured request passes untouched
	files, _ := filepath.Glob("../../fixtures/live/*/*.req.xml")
	testdata, _ := filepath.Glob("../sim/testdata/*.xml")
	files = append(files, testdata...)
	if len(files) == 0 {
		t.Fatal("no captured requests found")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := post(bytes.NewReader(b), int64(len(b))); status != 200 {
			t.Errorf("%s: %d", f, status)
		}
	}

	// a path the simulator does not serve never reaches the handler
	calls := h.calls.Load()
	for _, p := range []string{"/folder/x?dsName=y", "/nfc/x", "/guestFile", "/about", "/x"} {
		for _, m := range []string{"GET", "PUT", "POST"} {
			r, _ := http.NewRequest(m, srv.URL+p, strings.NewReader("x"))
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: %d, want 404", m, p, res.StatusCode)
			}
		}
	}
	if h.calls.Load() != calls {
		t.Error("an unserved path reached the handler")
	}
}

// An end tag with no start does not hide nesting from the depth check.
func TestTooDeepCountsUnmatchedEnds(t *testing.T) {
	body := strings.Repeat("</a>", 1000) + strings.Repeat("<a>", 1000) + strings.Repeat("</a>", 1000)
	if !tooDeep([]byte(body), MaxRequestDepth) {
		t.Error("unmatched end tags let a 1,000-deep body through")
	}
}

// A handler reached without Guard still answers an oversized body 413.
func TestBodyErrorIsTooLarge(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/sdk", strings.NewReader(strings.Repeat("x", MaxRequestBody+1)))
	if _, err := Body(r); err == nil {
		t.Fatal("an oversized body was read")
	} else {
		BodyError(rec, err)
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversized body: %d, want 413", rec.Code)
	}
}

// stallBody opens a connection that declares a body of size bytes, sends a
// few of them and then nothing more.
func stallBody(t *testing.T, addr string, size int) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fmt.Fprintf(c, "POST /sdk HTTP/1.1\r\nHost: sim.test\r\nContent-Type: text/xml\r\nContent-Length: %d\r\n\r\n<soapenv:Envelope>", size)
	return c
}

// Connections that declare a large body and then stall do not keep a small
// request from being read, and hold up a large one no longer than
// bodyReadTimeout.
func TestSlowBodiesDoNotHoldOthersUp(t *testing.T) {
	old := bodyReadTimeout
	bodyReadTimeout = 500 * time.Millisecond
	t.Cleanup(func() { bodyReadTimeout = old })
	srv := httptest.NewServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	t.Cleanup(srv.Close)
	for i := 0; i < 40; i++ {
		stallBody(t, srv.Listener.Addr().String(), MaxRequestBody)
	}
	time.Sleep(200 * time.Millisecond)
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Post(srv.URL+"/sdk", "text/xml", strings.NewReader("<a/>"))
	if err != nil {
		t.Fatalf("a small request behind 40 stalled bodies: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("a small request behind 40 stalled bodies: %d", res.StatusCode)
	}
	// and a large one is served once the stalled ones run out of time
	res, err = client.Post(srv.URL+"/sdk", "text/xml", strings.NewReader(strings.Repeat("x", smallBody+1)))
	if err != nil {
		t.Fatalf("a large request behind 40 stalled bodies: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("a large request behind 40 stalled bodies: %d", res.StatusCode)
	}
}

// A request that has released its slot (its body decoded) and then waits,
// however long, holds nothing of the listener's.
func TestParkedAnswersDoNotHoldOthersUp(t *testing.T) {
	release := make(chan struct{})
	var reached atomic.Int64
	srv := httptest.NewServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Release(r)
		reached.Add(1)
		<-release
	})))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	body := strings.Repeat("x", MaxRequestBody-1)
	for i := 0; i < 21; i++ {
		go func() {
			res, err := http.Post(srv.URL+"/sdk", "text/xml", strings.NewReader(body))
			if err == nil {
				res.Body.Close()
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for reached.Load() < 21 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := reached.Load(); n < 21 {
		t.Errorf("only %d of 21 requests reached the handler while the others were parked", n)
	}
}

// A body that stops arriving is cut after bodyReadTimeout, not after the
// connection's long read timeout, and the handler never sees it.
func TestStalledBodyIsCut(t *testing.T) {
	old := bodyReadTimeout
	bodyReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { bodyReadTimeout = old })
	var called atomic.Bool
	srv := httptest.NewServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called.Store(true) })))
	t.Cleanup(srv.Close)
	c := stallBody(t, srv.Listener.Addr().String(), 1000)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err := io.ReadAll(c)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("a stalled body was still being waited for after 3 s")
	}
	if called.Load() {
		t.Error("the handler was given a body that never arrived")
	}
}

// Once its body is in, a request keeps its context however long it is
// answered: the read deadline does not end it.
func TestLongAnswerKeepsItsContext(t *testing.T) {
	var cut atomic.Bool
	srv := httptest.NewUnstartedServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			cut.Store(true)
		case <-time.After(1500 * time.Millisecond):
		}
	})))
	srv.Config.ReadTimeout = 500 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	res, err := http.Post(srv.URL+"/sdk", "text/xml", strings.NewReader("<a/>"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if cut.Load() {
		t.Error("a request answered after the read timeout lost its context")
	}
}

// The body limit is 1 MiB: the largest request any client sends is 330 kB.
func TestBodyLimitIsOneMiB(t *testing.T) {
	srv := httptest.NewServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	t.Cleanup(srv.Close)
	for size, want := range map[int]int{1 << 20: http.StatusOK, 1<<20 + 1: http.StatusRequestEntityTooLarge} {
		res, err := http.Post(srv.URL+"/sdk", "text/xml", strings.NewReader(strings.Repeat("x", size)))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%d bytes: %d, want %d", size, res.StatusCode, want)
		}
	}
}

// Large bodies are decoded MaxLargeBodies at a time; one that cannot get a
// slot in time is answered 503, and small requests never wait for a slot.
func TestLargeBodiesAreBounded(t *testing.T) {
	old := slotWait
	slotWait = 300 * time.Millisecond
	t.Cleanup(func() { slotWait = old })
	release := make(chan struct{})
	var inside, most atomic.Int64
	srv := httptest.NewServer(Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := Body(r)
		if len(data) <= smallBody {
			return
		}
		n := inside.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-release
		inside.Add(-1)
	})))
	t.Cleanup(srv.Close)
	body := strings.Repeat("x", MaxRequestBody)
	const clients = MaxLargeBodies + 8
	statuses := make(chan int, clients)
	for i := 0; i < clients; i++ {
		go func() {
			res, err := http.Post(srv.URL+"/sdk", "text/xml", strings.NewReader(body))
			if err != nil {
				statuses <- 0
				return
			}
			res.Body.Close()
			statuses <- res.StatusCode
		}()
	}
	busy := 0
	for i := 0; i < clients-MaxLargeBodies; i++ {
		select {
		case s := <-statuses:
			if s == http.StatusServiceUnavailable {
				busy++
			}
		case <-time.After(10 * time.Second):
			t.Fatal("large bodies past the limit were neither taken nor turned away")
		}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Post(srv.URL+"/sdk", "text/xml", strings.NewReader(strings.Repeat("x", smallBody)))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Errorf("a small request while every slot was taken: %v %v", res, err)
	} else {
		res.Body.Close()
	}
	close(release)
	for i := clients - MaxLargeBodies; i < clients; i++ {
		<-statuses
	}
	if most.Load() > MaxLargeBodies {
		t.Errorf("%d large bodies were processed at once, want at most %d", most.Load(), MaxLargeBodies)
	}
	if busy != clients-MaxLargeBodies {
		t.Errorf("%d large bodies were turned away, want %d", busy, clients-MaxLargeBodies)
	}
}
