package sim

import (
	"net/http"
	"strings"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
	"github.com/sentania/vcenter-api-simulator/internal/serve"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/types"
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

// storageSessionKey reads the session id the storage services act on; see
// querylog.ReadStorageHeader, which the query log's session tag shares.
func storageSessionKey(body []byte) string { return querylog.ReadStorageHeader(body).Key }

func readStorageHeader(body []byte) querylog.StorageHeader { return querylog.ReadStorageHeader(body) }

// sessionState says why key is not a live session: "unknown-session" for a
// key no session has, "not-signed-in" for an entry of the session list that
// no sign-in answered with (a clone ticket), "expired" for a signed-in
// session that timed out. It is empty for a live session.
func (h *handler) sessionState(key string) string { return h.checkSession(key, false) }

// checkSession is sessionState; with use, a live session is also marked as
// used now, under the same lock as the check.
func (h *handler) checkSession(key string, use bool) string {
	timeout := time.Duration(h.timeout.Load())
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	view := probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager)
	h.signedMu.Lock()
	defer h.signedMu.Unlock()
	used, signed := h.signedIn[key]
	for _, session := range view.SessionList {
		if session.Key != key {
			continue
		}
		switch {
		case !signed:
			// AcquireCloneTicket files a one-use ticket in the same list; only a
			// key a sign-in answered with is a session
			return "not-signed-in"
		case timeout > 0 && time.Since(laterOf(session.LastActiveTime, used)) >= timeout:
			return "expired"
		}
		if use {
			h.signedIn[key] = time.Now()
		}
		return ""
	}
	if _, ok := h.timedOut[key]; ok {
		return "expired"
	}
	return "unknown-session"
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// idle reports whether a session has gone unused for timeout: on /sdk, which
// vcsim records, or by any request signedIn records. With use, a session that
// is not idle is marked as used now under the same lock, so that a sweep
// holding an older list of the sessions sees the request that was let in.
func (h *handler) idle(session types.UserSession, timeout time.Duration, use bool) bool {
	h.signedMu.Lock()
	defer h.signedMu.Unlock()
	used, signed := h.signedIn[session.Key]
	if time.Since(laterOf(session.LastActiveTime, used)) >= timeout {
		return true
	}
	if use && signed {
		h.signedIn[session.Key] = time.Now()
	}
	return false
}

// liveSession reports whether key is the id of a signed-in /sdk session that
// has not timed out.
func (h *handler) liveSession(key string) bool {
	return key != "" && h.sessionState(key) == ""
}

// useSession is liveSession for a call the session makes: the call counts as
// activity, so a client that only asks the storage services stays signed in.
func (h *handler) useSession(key string) bool {
	return key != "" && h.checkSession(key, true) == ""
}

// serveSms answers the one request above and leaves every other request on
// /sms/sdk to the mux, which has no handler for it.
func (h *handler) serveSms(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != smsPath || r.Method != http.MethodPost {
		return false
	}
	body, err := serve.Body(r)
	if err != nil {
		serve.BodyError(w, err)
		return true
	}
	var req smsAboutRequest
	if err := decodeOperation(body, &req); err != nil ||
		req.This.typ() != "SmsServiceInstance" || strings.TrimSpace(req.This.Value) != "ServiceInstance" {
		rewind(r, body)
		return false
	}
	if !h.useSession(storageSessionKey(body)) {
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
