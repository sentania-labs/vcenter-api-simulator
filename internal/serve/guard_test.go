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
