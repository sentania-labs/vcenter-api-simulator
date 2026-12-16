package sim

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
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

// fixedProperties are properties a real vCenter answers with one value on
// every cluster, which the vendored model lacks (configManagerEnabled) or
// leaves unset (lifecycleManaged). Both values are those of a real vCenter
// 9.1.1 capture.
var fixedProperties = map[string]map[string]fixedValue{
	"ClusterComputeResource": {
		"configManagerEnabled": {"xsd:boolean", "false"},
		"lifecycleManaged":     {"xsd:boolean", "true"},
	},
}

type fixedValue struct{ typ, text string }

// propertyAliases are names a real vCenter answers with the value of another
// property of the same object. summaryEx on a cluster is listed by a real
// vCenter with the type of summary; that it holds the same value is assumed.
var propertyAliases = map[string]map[string]string{
	"ClusterComputeResource": {"summaryEx": "summary"},
}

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

// fetchProperty reads the property name of a Fetch request.
func fetchProperty(body []byte) string {
	d := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok {
			if se.Name.Local == "prop" {
				var v struct {
					Text string `xml:",chardata"`
				}
				if d.DecodeElement(&v, &se) != nil {
					return ""
				}
				return strings.TrimSpace(v.Text)
			}
		}
	}
}

// aliasFetch rewrites the property of a Fetch to the property whose value it
// shares, for the type the request names.
func aliasFetch(body []byte, typ string) []byte {
	prop := fetchProperty(body)
	target, ok := propertyAliases[typ][prop]
	if !ok {
		return body
	}
	return fetchPropRe.ReplaceAll(body, []byte("${1}"+target+"${2}"))
}

var fetchPropRe = regexp.MustCompile(`(<(?:[A-Za-z0-9_]+:)?prop[^>]*>\s*)[A-Za-z0-9_.]+(\s*</(?:[A-Za-z0-9_]+:)?prop>)`)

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
	typ  string
	prop string
	// request is the body of the Fetch, to say where a fault was found in it
	request []byte
	signed  bool // the request carries a session this server signed in
	status  int
	body    bytes.Buffer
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
	if f.status == http.StatusOK {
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
	}
	if f.signed && f.status == http.StatusInternalServerError {
		if m := invalidProperty.FindSubmatch(f.body.Bytes()); m != nil && f.request != nil {
			// a name the API does not have: refused as a real vCenter refuses it
			f.ResponseWriter.Header().Set("Content-Type", "text/xml;charset=utf-8")
			f.ResponseWriter.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(f.ResponseWriter, unableToLocate(string(m[1]), f.request))
			return
		}
	}
	f.Header().Del("Content-Length")
	f.ResponseWriter.WriteHeader(f.status)
	_, _ = f.ResponseWriter.Write(f.body.Bytes())
}

// unableToLocate is the fault a real vCenter 9.1.1 answers a Fetch of a name
// the API does not have for the type with: InvalidRequest, and a text that
// says where in the request the name was, by line and column of the start of
// the Fetch, the SOAP body, the envelope and the request.
func unableToLocate(name string, request []byte) string {
	at := func(offset int64) string {
		line := 1 + bytes.Count(request[:offset], []byte("\n"))
		col := int(offset) - (bytes.LastIndexByte(request[:offset], '\n') + 1)
		return fmt.Sprintf("at line %d, column %d", line, col)
	}
	starts := map[string]int64{}
	d := xml.NewDecoder(bytes.NewReader(request))
	for {
		before := d.InputOffset()
		tok, err := d.Token()
		if err != nil {
			break
		}
		if se, ok := tok.(xml.StartElement); ok {
			if _, seen := starts[se.Name.Local]; !seen {
				starts[se.Name.Local] = before
			}
		}
	}
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace
	text := fmt.Sprintf("\nUnable to locate property \"%s\"\n\nwhile parsing call information for managed property fetch\n%s\n\nwhile parsing SOAP body\n%s\n\nwhile parsing SOAP envelope\n%s\n\nwhile parsing HTTP request before method was determined\nat line 1, column 0",
		name, at(starts["Fetch"]), at(starts["Body"]), at(starts["Envelope"]))
	return `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:soapenc="http://schemas.xmlsoap.org/soap/encoding/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><soapenv:Fault><faultcode>ServerFaultCode</faultcode><faultstring>` +
		escape(text) + `</faultstring><detail><InvalidRequestFault xmlns="urn:vim25" xsi:type="InvalidRequest"></InvalidRequestFault></detail></soapenv:Fault></soapenv:Body></soapenv:Envelope>`
}
