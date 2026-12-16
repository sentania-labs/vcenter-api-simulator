package sim

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"strings"

	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// A Fetch of a property that the vSphere API defines for the type but the
// object has not set is answered by a real vCenter with HTTP 200 and an empty
// FetchResponse: no returnval and no fault. The vendored simulator answers two
// such reads wrongly. A property its object model does not carry at all
// (networkBootMode on a compute resource) is an InvalidProperty fault. A
// property the model carries but the object leaves unset (hciConfig on a
// cluster) comes back as a RetrievePropertiesExResponse, which is not a
// FetchResponse. A name the API does not define for the type still faults.

// unmodelledProperties are API properties, by managed object type, that the
// vendored object model lacks. Every one is unset on the simulator's objects.
var unmodelledProperties = map[string]map[string]bool{
	"ComputeResource":        {"networkBootMode": true},
	"ClusterComputeResource": {"networkBootMode": true},
}

type emptyFetchResponse struct {
	XMLName xml.Name `xml:"urn:vim25 FetchResponse"`
}

// unsetFetch answers a Fetch of an unmodelled API property for an object of
// that type, for a signed-in session. Anything else is left to the mux.
func (h *handler) unsetFetch(w http.ResponseWriter, r *http.Request, body []byte) bool {
	req := decodeSOAPRequest(body)
	if req.operation != "Fetch" || len(req.texts) != 1 || !unmodelledProperties[req.targetType][strings.TrimSpace(req.texts[0])] {
		return false
	}
	cookie, err := r.Cookie(soap.SessionCookieName)
	if err != nil || !h.liveSOAPSession(cookie.Value) {
		return false
	}
	if h.registry.Get(types.ManagedObjectReference{Type: req.targetType, Value: req.this}) == nil {
		return false
	}
	encodeSOAP(w, http.StatusOK, &emptyFetchResponse{})
	return true
}

// fetchShape holds a Fetch answer back so that a property read the collector
// answered as a RetrievePropertiesExResponse (the object has it unset) goes
// out as the empty FetchResponse a real vCenter gives.
type fetchShape struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (f *fetchShape) WriteHeader(status int) {
	if f.status == 0 {
		f.status = status
	}
}

func (f *fetchShape) Write(b []byte) (int, error) { return f.body.Write(b) }

func (f *fetchShape) finish() {
	if f.status == 0 {
		f.status = http.StatusOK
	}
	if f.status == http.StatusOK && bytes.Contains(f.body.Bytes(), []byte("<RetrievePropertiesExResponse")) {
		encodeSOAP(f.ResponseWriter, http.StatusOK, &emptyFetchResponse{})
		return
	}
	f.Header().Del("Content-Length")
	f.ResponseWriter.WriteHeader(f.status)
	_, _ = f.ResponseWriter.Write(f.body.Bytes())
}
