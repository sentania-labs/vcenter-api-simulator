package querylog

import (
	"bytes"
	"strings"

	"github.com/vmware/govmomi/vim25/xml"
)

// StorageHeader is what the SOAP header of a storage call holds: whether
// there is one, the names of its child elements, and the text of the
// vcSessionCookie element.
type StorageHeader struct {
	HasHeader  bool
	Elements   []string
	HasSession bool
	SessionNS  string // of the first element named vcSessionCookie: "vim25", "other" or "none"
	Value      string // the text of the session element, as sent, trimmed
	Key        string // value with one pair of double quotes taken off
}

// ReadStorageHeader reads the header of a /pbm or /sms/sdk call the way the
// storage services' session check does, and the query log tags that
// session with the same reading. The session id is the vcSessionCookie
// element, which counts only as a direct child of the first SOAP Header of
// the envelope, in any namespace or none.
//
// A client may copy the id as the vmware_soap_session cookie carries it, in
// double quotes; one surrounding pair of them is not part of the id, and
// neither is white space around the element's text.
func ReadStorageHeader(body []byte) StorageHeader {
	const envNS = "http://schemas.xmlsoap.org/soap/envelope/"
	h := StorageHeader{SessionNS: "none"}
	first := false // inside the first envelope-level Header; a second one is ignored
	d := xml.NewDecoder(bytes.NewReader(body))
	var path []string
	for {
		tok, err := d.Token()
		if err != nil {
			return h
		}
		switch t := tok.(type) {
		case xml.EndElement:
			path = path[:len(path)-1]
		case xml.StartElement:
			if first && len(path) == 2 && path[0] == "Envelope" && path[1] == "Header" {
				h.Elements = append(h.Elements, t.Name.Local)
				if h.SessionNS == "none" && t.Name.Local == "vcSessionCookie" {
					h.SessionNS = "other"
					if t.Name.Space == "urn:vim25" {
						h.SessionNS = "vim25"
					}
				}
				if !h.HasSession && t.Name.Local == "vcSessionCookie" {
					var v struct {
						Value string `xml:",chardata"`
					}
					if d.DecodeElement(&v, &t) != nil {
						return h
					}
					h.HasSession, h.Value = true, strings.TrimSpace(v.Value)
					h.Key = h.Value
					if n := len(h.Key); n >= 2 && h.Key[0] == '"' && h.Key[n-1] == '"' {
						h.Key = h.Key[1 : n-1]
					}
					continue
				}
			}
			if len(path) < 2 && t.Name.Space != envNS {
				return h
			}
			if len(path) == 1 && t.Name.Local == "Body" {
				return h
			}
			if len(path) == 1 && t.Name.Local == "Header" {
				first = !h.HasHeader
				h.HasHeader = true
			}
			path = append(path, t.Name.Local)
		}
	}
}
