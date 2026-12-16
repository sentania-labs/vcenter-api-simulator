package sim

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"regexp"
	"slices"
	"strings"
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

// clusterTypes are the types a request may name a cluster by: its own and its
// superclass.
var clusterTypes = []string{"ComputeResource", "ClusterComputeResource"}

// fixedProperties are properties a real vCenter answers with one value on
// every cluster, which the vendored model lacks (configManagerEnabled) or
// leaves unset (lifecycleManaged). Both values are those of a real vCenter
// 9.1.1 capture. A value the model has set is not replaced: only a read that
// found none is answered from here.
var fixedProperties = map[string]map[string]fixedValue{}

func init() {
	for _, typ := range clusterTypes {
		fixedProperties[typ] = map[string]fixedValue{
			"configManagerEnabled": {"xsd:boolean", "false"},
			"lifecycleManaged":     {"xsd:boolean", "true"},
		}
	}
}

type fixedValue struct{ typ, text string }

type typedFetchResponse struct {
	XMLName   xml.Name `xml:"urn:vim25 FetchResponse"`
	Returnval struct {
		Type string `xml:"xsi:type,attr"`
		Text string `xml:",chardata"`
	} `xml:"returnval"`
}

func typedFetch(v fixedValue) *typedFetchResponse {
	var r typedFetchResponse
	r.Returnval.Type, r.Returnval.Text = v.typ, v.text
	return &r
}

// fetchProperty reads the property name of a Fetch request: the prop element
// directly inside the Fetch operation in the SOAP body, and no other element
// of that name.
func fetchProperty(body []byte) string {
	d := xml.NewDecoder(bytes.NewReader(body))
	var path []string
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "prop" && strings.Join(path, "/") == "Envelope/Body/Fetch" {
				var v struct {
					Text string `xml:",chardata"`
				}
				if d.DecodeElement(&v, &t) != nil {
					return ""
				}
				return strings.TrimSpace(v.Text)
			}
			path = append(path, t.Name.Local)
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
}

// summaryExFetch is the request that reads the summary of the cluster a Fetch
// of summaryEx named, for an answer after the fact: a real vCenter lists
// summaryEx with the type of summary, and its value is assumed to be the same.
func summaryExFetch(request []byte) []byte {
	req := decodeSOAPRequest(request)
	var esc bytes.Buffer
	_ = xml.EscapeText(&esc, []byte(req.this))
	var typ bytes.Buffer
	_ = xml.EscapeText(&typ, []byte(req.targetType))
	return []byte(`<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><Fetch xmlns="urn:vim25"><_this type="` +
		typ.String() + `">` + esc.String() + `</_this><prop>summary</prop></Fetch></soapenv:Body></soapenv:Envelope>`)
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
	prop   string
	signed bool // the request carries a session this server signed in
	status int
	body   bytes.Buffer
	// summary reads the summary of the cluster the request named, as the
	// normal /sdk handling would answer a Fetch of summary
	summary func() (int, []byte)
}

func (f *fetchShape) WriteHeader(status int) {
	if f.status == 0 {
		f.status = status
	}
}

func (f *fetchShape) Write(b []byte) (int, error) { return f.body.Write(b) }

// answeredWithoutValue is true when the handling found no value: the property
// is not in the model (InvalidProperty) or the object leaves it unset.
func (f *fetchShape) answeredWithoutValue() bool {
	if f.status == 0 || f.status == http.StatusOK {
		return bytes.Contains(f.body.Bytes(), []byte("<RetrievePropertiesExResponse"))
	}
	return f.status == http.StatusInternalServerError && invalidProperty.Match(f.body.Bytes())
}

func (f *fetchShape) finish() {
	if f.status == 0 {
		f.status = http.StatusOK
	}
	if v, ok := fixedProperties[f.typ][f.prop]; ok && f.signed && f.answeredWithoutValue() {
		encodeSOAP(f.ResponseWriter, http.StatusOK, typedFetch(v))
		return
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
		if m := invalidProperty.FindSubmatch(f.body.Bytes()); m != nil && string(m[1]) == "summaryEx" && f.summary != nil && slices.Contains(clusterTypes, f.typ) {
			if status, answer := f.summary(); status == http.StatusOK && bytes.Contains(answer, []byte("<FetchResponse")) {
				f.ResponseWriter.Header().Set("Content-Type", "text/xml;charset=utf-8")
				f.ResponseWriter.WriteHeader(http.StatusOK)
				_, _ = f.ResponseWriter.Write(answer)
				return
			}
			encodeSOAP(f.ResponseWriter, http.StatusOK, &emptyFetchResponse{})
			return
		}
	}
	f.Header().Del("Content-Length")
	f.ResponseWriter.WriteHeader(f.status)
	_, _ = f.ResponseWriter.Write(f.body.Bytes())
}
