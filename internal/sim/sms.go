package sim

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/xml"
)

// The storage monitoring service is where a tool asks about storage providers.
// Only the request a Java client sends first is answered here: QueryAboutInfo
// on the SmsServiceInstance. Nothing else on /sms/sdk is answered, and the rest
// stays in the unanswered capture.
//
// QueryAboutInfo requires the StorageViews.View privilege, as on a real
// vCenter: the session is the id of a live /sdk session in the vcSessionCookie
// SOAP header. The vmware_soap_session HTTP cookie does not count. Without one
// the call is answered with the same NotAuthenticated fault the real server
// sends.
//
// Upstream govmomi's sms and pbm simulators are not used, as for /pbm.
const (
	smsPath = "/sms/sdk"
	// smsCookiePath scopes the anonymous cookie to the service, so that it
	// does not replace the /sdk login cookie in a shared cookie jar.
	smsCookiePath = "/sms"
)

type smsAboutRequest struct {
	XMLName xml.Name `xml:"urn:sms QueryAboutInfo"`
	This    pbmThis  `xml:"urn:sms _this"`
}

// smsAboutInfo has its elements in the order of the SmsAboutInfo schema. The
// vasaApiVersion is sent, as the real server does. The declared return type is SmsAboutInfo
// itself, so the element carries no xsi:type.
type smsAboutInfo struct {
	Name           string `xml:"name"`
	FullName       string `xml:"fullName"`
	Vendor         string `xml:"vendor"`
	APIVersion     string `xml:"apiVersion"`
	InstanceUUID   string `xml:"instanceUuid"`
	VasaAPIVersion string `xml:"vasaApiVersion"`
}

type smsAboutResponse struct {
	XMLName   xml.Name     `xml:"urn:sms QueryAboutInfoResponse"`
	SMS       string       `xml:"xmlns:sms,attr"`
	Returnval smsAboutInfo `xml:"returnval"`
}

// smsFault is the SOAP fault a real vCenter answers with when the session is
// missing: faultcode ServerFaultCode, an empty faultstring, and a
// NotAuthenticated detail naming the privilege.
type smsFault struct {
	XMLName xml.Name       `xml:"soapenv:Fault"`
	Code    string         `xml:"faultcode"`
	String  string         `xml:"faultstring"`
	Detail  smsFaultDetail `xml:"detail"`
}

type smsFaultDetail struct {
	Fault smsRuntimeFault `xml:"RuntimeFaultFault"`
}

type smsRuntimeFault struct {
	XSIType     string      `xml:"xsi:type,attr"`
	Namespace   string      `xml:"xmlns,attr"`
	SMS         string      `xml:"xmlns:sms,attr"`
	VIM25       string      `xml:"xmlns:vim25,attr"`
	Object      smsFaultRef `xml:"vim25:object"`
	PrivilegeID string      `xml:"vim25:privilegeId"`
}

type smsFaultRef struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

func smsNotAuthenticated() *smsFault {
	return &smsFault{
		Code: "ServerFaultCode",
		Detail: smsFaultDetail{Fault: smsRuntimeFault{
			XSIType:     "vim25:NotAuthenticated",
			Namespace:   "urn:sms",
			SMS:         "urn:sms",
			VIM25:       "urn:vim25",
			Object:      smsFaultRef{Type: "ServiceInstance", Value: "ServiceInstance"},
			PrivilegeID: "StorageViews.View",
		}},
	}
}

// storageHeader is what the SOAP header of a storage call holds: whether
// there is one, the names of its child elements, and the text of the
// vcSessionCookie element.
type storageHeader struct {
	hasHeader  bool
	elements   []string
	hasSession bool
	sessionNS  string // of the first element named vcSessionCookie: "vim25", "other" or "none"
	value      string // the text of the session element, as sent, trimmed
	key        string // value with one pair of double quotes taken off
}

// storageSessionKey reads the session id from the vcSessionCookie element, which
// counts only as a direct child of the SOAP Header, in any namespace or none.
//
// A client may copy the id as the vmware_soap_session cookie carries it, in
// double quotes; one surrounding pair of them is not part of the id, and
// neither is white space around the element's text.
func storageSessionKey(body []byte) string { return readStorageHeader(body).key }

func readStorageHeader(body []byte) storageHeader {
	const envNS = "http://schemas.xmlsoap.org/soap/envelope/"
	h := storageHeader{sessionNS: "none"}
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
				h.elements = append(h.elements, t.Name.Local)
				if h.sessionNS == "none" && t.Name.Local == "vcSessionCookie" {
					h.sessionNS = "other"
					if t.Name.Space == "urn:vim25" {
						h.sessionNS = "vim25"
					}
				}
				if !h.hasSession && t.Name.Local == "vcSessionCookie" {
					var v struct {
						Value string `xml:",chardata"`
					}
					if d.DecodeElement(&v, &t) != nil {
						return h
					}
					h.hasSession, h.value = true, strings.TrimSpace(v.Value)
					h.key = h.value
					if n := len(h.key); n >= 2 && h.key[0] == '"' && h.key[n-1] == '"' {
						h.key = h.key[1 : n-1]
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
				first = !h.hasHeader
				h.hasHeader = true
			}
			path = append(path, t.Name.Local)
		}
	}
}

// sessionState says why key is not a live session: "unknown-session" for a
// key no session has, "not-signed-in" for an entry of the session list that
// no sign-in answered with (a clone ticket), "expired" for a signed-in
// session that timed out. It is empty for a live session.
func (h *handler) sessionState(key string) string {
	timeout := time.Duration(h.timeout.Load())
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	view := probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager)
	h.signedMu.Lock()
	_, signed := h.signedIn[key]
	h.signedMu.Unlock()
	for _, session := range view.SessionList {
		if session.Key != key {
			continue
		}
		switch {
		case !signed:
			// AcquireCloneTicket files a one-use ticket in the same list; only a
			// key a sign-in answered with is a session
			return "not-signed-in"
		case timeout > 0 && time.Since(session.LastActiveTime) >= timeout:
			return "expired"
		}
		return ""
	}
	return "unknown-session"
}

// liveSession reports whether key is the id of a signed-in /sdk session that
// has not timed out.
func (h *handler) liveSession(key string) bool {
	return key != "" && h.sessionState(key) == ""
}

// serveSms answers the one request above and leaves every other request on
// /sms/sdk to the mux, which has no handler for it.
func (h *handler) serveSms(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != smsPath || r.Method != http.MethodPost {
		return false
	}
	body, err := readBody(r, maxLocalSOAPBody)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}
	var req smsAboutRequest
	if err := decodeOperation(body, &req); err != nil ||
		req.This.typ() != "SmsServiceInstance" || strings.TrimSpace(req.This.Value) != "ServiceInstance" {
		rewind(r, body)
		return false
	}
	if !h.liveSession(storageSessionKey(body)) {
		h.logStorageRefusal(smsPath, "QueryAboutInfo", body)
		// the fault is the real server's answer, not a request left unanswered
		querylog.Note(r, false, "", "")
		anonymousCookieAt(w, smsCookiePath)
		encodeSOAP(w, http.StatusInternalServerError, smsNotAuthenticated())
		return true
	}
	anonymousCookieAt(w, smsCookiePath)
	encodeSOAP(w, http.StatusOK, &smsAboutResponse{SMS: "urn:sms", Returnval: h.smsAbout()})
	return true
}

func (h *handler) smsAbout() smsAboutInfo {
	about := smsAboutInfo{
		Name:           "VMware vCenter Storage Monitoring Service",
		FullName:       "VMware vCenter Storage Monitoring Service 5.0.0",
		Vendor:         "VMware, Inc.",
		APIVersion:     "5.0.0",
		VasaAPIVersion: "6.0",
	}
	if h.sim != nil && h.sim.Topology != nil {
		about.InstanceUUID = h.sim.Topology.InstanceUUID
	}
	return about
}
