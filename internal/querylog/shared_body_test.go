package querylog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	listener "github.com/sentania/vcenter-api-simulator/internal/serve"
)

// With debug capture on, the layers behind capture take the body the
// listener read, not a second copy.
func TestDebugCaptureSharesTheBody(t *testing.T) {
	c, _ := debugCapture(t, Settings{Debug: true})
	var outer, inner *byte
	h := listener.Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := listener.Body(r); len(b) > 0 {
			outer = &b[0]
		}
		c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if b, _ := listener.Body(r); len(b) > 0 {
				inner = &b[0]
			}
		})).ServeHTTP(w, r)
	}))
	for _, path := range []string{"/sdk", "/ls/sdk", "/api/session"} {
		outer, inner = nil, nil
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(loginEnvelope))
		req.Header.Set("Content-Type", "text/xml; charset=utf-8")
		h.ServeHTTP(httptest.NewRecorder(), req)
		if outer == nil || inner != outer {
			t.Errorf("%s: the body behind capture is a second copy", path)
		}
	}
}
