package sim

import (
	"net/http"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
	"github.com/vmware/govmomi/vim25/xml"
)

// The storage policy listing: PbmQueryProfile on the profile manager, read
// with a signed-in session as on a real vCenter. Only the storage resource
// type is answered, and only the two categories seen on a real vCenter.
// Anything else on /pbm stays unanswered.

type pbmQueryProfileRequest struct {
	XMLName      xml.Name `xml:"urn:pbm PbmQueryProfile"`
	This         pbmThis  `xml:"urn:pbm _this"`
	ResourceType struct {
		Type string `xml:"urn:pbm resourceType"`
	} `xml:"urn:pbm resourceType"`
	Category string `xml:"urn:pbm profileCategory"`
}

// pbmFault is the SOAP fault a real vCenter answers the policy calls with
// when the session is missing: NotAuthenticated, naming the profile manager
// and the StorageProfile.View privilege.
type pbmFault struct {
	XMLName xml.Name       `xml:"soapenv:Fault"`
	Code    string         `xml:"faultcode"`
	String  string         `xml:"faultstring"`
	Detail  pbmFaultDetail `xml:"detail"`
}

type pbmFaultDetail struct {
	Fault pbmRuntimeFault `xml:"RuntimeFaultFault"`
}

type pbmRuntimeFault struct {
	XSIType     string      `xml:"xsi:type,attr"`
	Namespace   string      `xml:"xmlns,attr"`
	PBM         string      `xml:"xmlns:pbm,attr"`
	VIM25       string      `xml:"xmlns:vim25,attr"`
	Object      smsFaultRef `xml:"vim25:object"`
	PrivilegeID string      `xml:"vim25:privilegeId"`
}

func pbmNotAuthenticated() *pbmFault {
	return &pbmFault{
		Code: "ServerFaultCode",
		Detail: pbmFaultDetail{Fault: pbmRuntimeFault{
			XSIType:     "vim25:NotAuthenticated",
			Namespace:   "urn:pbm",
			PBM:         "urn:pbm",
			VIM25:       "urn:vim25",
			Object:      smsFaultRef{Type: "PbmProfileProfileManager", Value: "ProfileManager"},
			PrivilegeID: "StorageProfile.View",
		}},
	}
}

// servePbmProfiles answers the policy calls above, and reports false for any
// other request so that it stays unanswered.
func (h *handler) servePbmProfiles(w http.ResponseWriter, r *http.Request, body []byte) bool {
	var req pbmQueryProfileRequest
	if err := decodeOperation(body, &req); err != nil ||
		req.This.typ() != "PbmProfileProfileManager" || strings.TrimSpace(req.This.Value) != "ProfileManager" ||
		strings.TrimSpace(req.ResourceType.Type) != "STORAGE" {
		rewind(r, body)
		return false
	}
	if !h.liveSession(storageSessionKey(body)) {
		// the fault is the real server's answer, not a request left unanswered
		querylog.Note(r, false, "", "")
		anonymousCookieAt(w, pbmPath)
		encodeSOAP(w, http.StatusInternalServerError, pbmNotAuthenticated())
		return true
	}
	rewind(r, body)
	return false
}
