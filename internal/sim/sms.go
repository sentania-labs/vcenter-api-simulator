package sim

import (
	"net/http"
	"strings"

	"github.com/vmware/govmomi/vim25/xml"
)

// The storage monitoring service is where a tool asks about storage providers.
// Only the request a Java client sends first is answered here: QueryAboutInfo
// on the SmsServiceInstance. Nothing else on /sms/sdk is answered, and the rest
// stays in the unanswered capture.
//
// The Storage Monitoring API reference says QueryAboutInfo requires the
// StorageViews.View privilege. It is answered without a session for now, as the
// lab client's cookie for this call is not known.
//
// Upstream govmomi's sms and pbm simulators are not used, as for /pbm.
const (
	smsPath = "/sms/sdk"
)

type smsAboutRequest struct {
	XMLName xml.Name `xml:"urn:sms QueryAboutInfo"`
	This    pbmThis  `xml:"urn:sms _this"`
}

// smsAboutInfo has its elements in the order of the SmsAboutInfo schema. The
// optional vasaApiVersion is left out. The declared return type is SmsAboutInfo
// itself, so the element carries no xsi:type.
type smsAboutInfo struct {
	Name         string `xml:"name"`
	FullName     string `xml:"fullName"`
	Vendor       string `xml:"vendor"`
	APIVersion   string `xml:"apiVersion"`
	InstanceUUID string `xml:"instanceUuid"`
}

type smsAboutResponse struct {
	XMLName   xml.Name     `xml:"urn:sms QueryAboutInfoResponse"`
	Returnval smsAboutInfo `xml:"returnval"`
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
	encodeSOAP(w, http.StatusOK, &smsAboutResponse{Returnval: h.smsAbout()})
	return true
}

func (h *handler) smsAbout() smsAboutInfo {
	about := smsAboutInfo{
		Name:       "VMware vCenter Storage Monitoring Service",
		FullName:   "VMware vCenter Storage Monitoring Service",
		Vendor:     "VMware, Inc.",
		APIVersion: "5.0",
	}
	if h.sim != nil && h.sim.Topology != nil {
		about.InstanceUUID = h.sim.Topology.InstanceUUID
	}
	return about
}
