package sim

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"regexp"
)

// A Fetch of a property that the vSphere API defines for the type but the
// object has not set is answered by a real vCenter with HTTP 200 and an empty
// FetchResponse: no returnval and no fault. The vendored simulator answers two
// such reads wrongly. The normal /sdk handling runs in full (session, activity,
// path, superclass references, decoding) and only these two answers are
// rewritten afterwards. A property its object model does not carry at all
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

// invalidProperty reads the property name out of an InvalidProperty fault.
var invalidProperty = regexp.MustCompile(`<InvalidPropertyFault[^>]*><name>([^<]*)</name>`)

// fetchShape holds a Fetch answer back so that a property read the collector
// answered as a RetrievePropertiesExResponse (the object has it unset), or as
// InvalidProperty for a listed API property the model lacks, goes out as the
// empty FetchResponse a real vCenter gives.
type fetchShape struct {
	http.ResponseWriter
	typ    string
	signed bool // the request carries a session this server signed in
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
	if f.signed && f.status == http.StatusInternalServerError {
		if m := invalidProperty.FindSubmatch(f.body.Bytes()); m != nil && unmodelledProperties[f.typ][string(m[1])] {
			encodeSOAP(f.ResponseWriter, http.StatusOK, &emptyFetchResponse{})
			return
		}
	}
	f.Header().Del("Content-Length")
	f.ResponseWriter.WriteHeader(f.status)
	_, _ = f.ResponseWriter.Write(f.body.Bytes())
}
