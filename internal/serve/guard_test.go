package serve

import (
	"bytes"
	"io"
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

	deep := strings.Repeat("<a>", 200_000) + strings.Repeat("</a>", 200_000)
	shallowEnough := strings.Repeat("<a>", MaxRequestDepth) + strings.Repeat("</a>", MaxRequestDepth)
	tooDeepByOne := strings.Repeat("<a>", MaxRequestDepth+1) + strings.Repeat("</a>", MaxRequestDepth+1)
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"200,000 nested elements":    {deep, 400},
		"unclosed nesting":           {strings.Repeat("<a>", 200_000), 400},
		"nested JSON":                {strings.Repeat("[", 200_000) + strings.Repeat("]", 200_000), 400},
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

// Concurrent bodies under the size limit share a byte budget: no more than
// MaxBodiesInFlight of them are held at once, and a request that cannot get
// its share in time is answered 503 instead of being read.
func TestGuardBoundsBodiesInFlight(t *testing.T) {
	old := budgetWait
	budgetWait = 300 * time.Millisecond
	t.Cleanup(func() { budgetWait = old })
	release := make(chan struct{})
	var inside, most atomic.Int64
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := Body(r)
		n := inside.Add(int64(len(data)))
		for {
			m := most.Load()
			if n <= m || most.CompareAndSwap(m, n) {
				break
			}
		}
		<-release
		inside.Add(-int64(len(data)))
	})
	srv := httptest.NewServer(Guard(h))
	t.Cleanup(srv.Close)
	size := MaxRequestBody - 1
	body := strings.Repeat("x", size)
	const clients = 20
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
	busy, answered := 0, 0
	deadline := time.After(10 * time.Second)
wait:
	for answered < clients-MaxBodiesInFlight/MaxRequestBody {
		select {
		case s := <-statuses:
			answered++
			if s == http.StatusServiceUnavailable {
				busy++
			}
		case <-deadline:
			break wait
		}
	}
	close(release)
	for ; answered < clients; answered++ {
		<-statuses
	}
	if most.Load() > MaxBodiesInFlight {
		t.Errorf("%d MiB of bodies were held at once, want at most %d MiB", most.Load()>>20, MaxBodiesInFlight>>20)
	}
	if busy == 0 {
		t.Error("no request was turned away while the budget was full")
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
