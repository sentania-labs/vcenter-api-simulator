package sim

import (
	"net/http"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/querylog"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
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
	switch strings.TrimSpace(req.Category) {
	case "REQUIREMENT":
		anonymousCookieAt(w, pbmPath)
		resp := &pbmQueryProfileResponse{PBM: "urn:pbm"}
		for _, p := range h.pbmPolicies() {
			resp.Returnval = append(resp.Returnval, pbmProfileID{UniqueID: p.ID})
		}
		encodeSOAP(w, http.StatusOK, resp)
		return true
	}
	rewind(r, body)
	return false
}

type pbmProfileID struct {
	UniqueID string `xml:"uniqueId"`
}

type pbmQueryProfileResponse struct {
	XMLName   xml.Name       `xml:"urn:pbm PbmQueryProfileResponse"`
	PBM       string         `xml:"xmlns:pbm,attr"`
	Returnval []pbmProfileID `xml:"returnval"`
}

// pbmPolicy is a storage policy of this simulator: the default policy of a
// vSAN cluster, whose id the topology draws from the cluster's identity and
// so keeps across restarts.
type pbmPolicy struct {
	ID, Name, Description string
	ESA                   bool
}

// pbmPolicies lists the storage policies the simulator has, in cluster
// order. The real vCenter's built-in policies are not modeled. A policy name
// is unique in a vCenter, so with several vSAN clusters each carries its
// cluster's name.
func (h *handler) pbmPolicies() []pbmPolicy {
	if h.sim == nil || h.sim.Topology == nil {
		return nil
	}
	var vsan []*topology.Cluster
	for _, cl := range h.sim.Topology.Clusters() {
		if cl.VSAN() && cl.PolicyUUID != "" {
			vsan = append(vsan, cl)
		}
	}
	var out []pbmPolicy
	for _, cl := range vsan {
		p := pbmPolicy{ID: cl.PolicyUUID, ESA: cl.Spec.Architecture != "osa"}
		p.Name, p.Description = "vSAN Default Storage Policy", "Storage policy used as default for vSAN datastores"
		if p.ESA {
			p.Name, p.Description = "vSAN ESA Default Policy - RAID5", "Storage policy used as default for vSAN ESA datastores"
		}
		if len(vsan) > 1 {
			p.Name += " (" + cl.Name + ")"
		}
		out = append(out, p)
	}
	return out
}
