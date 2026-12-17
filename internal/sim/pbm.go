package sim

import (
	"net/http"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/serve"
	"github.com/vmware/govmomi/vim25/xml"
)

// The storage policy service is where a tool asks for storage policies. Only
// the request a Java client sends first is answered here: Fetch of the
// content property of the PbmServiceInstance, and PbmRetrieveServiceContent,
// both without a sign-in. Nothing else on /pbm is answered, and the rest stays
// in the unanswered capture.
//
// Upstream govmomi's pbm simulator is not used: ServeSDK sends every Fetch
// through a registry that needs a VIM ServiceInstance, which the PBM registry
// lacks, so a bare import can panic.
const (
	pbmPath = "/pbm"
)

type pbmFetchRequest struct {
	XMLName xml.Name `xml:"urn:pbm Fetch"`
	This    pbmThis  `xml:"urn:pbm _this"`
	Props   []string `xml:"urn:pbm prop"`
}

// pbmThis keeps the attributes whole, so that only an unqualified type
// attribute counts: a type in another namespace is not the one asked for.
type pbmThis struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Value string     `xml:",chardata"`
}

func (t pbmThis) typ() string {
	for _, a := range t.Attrs {
		if a.Name.Space == "" && a.Name.Local == "type" {
			return a.Value
		}
	}
	return ""
}

// pbmRef is a managed object reference element.
type pbmRef struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type pbmAboutInfo struct {
	Name         string `xml:"name"`
	Version      string `xml:"version"`
	InstanceUUID string `xml:"instanceUuid"`
}

// pbmContent has its elements in the order of the PbmServiceInstanceContent
// schema.
type pbmContent struct {
	Type                      string       `xml:"xsi:type,attr,omitempty"`
	AboutInfo                 pbmAboutInfo `xml:"aboutInfo"`
	SessionManager            pbmRef       `xml:"sessionManager"`
	CapabilityMetadataManager pbmRef       `xml:"capabilityMetadataManager"`
	ProfileManager            pbmRef       `xml:"profileManager"`
	ComplianceManager         pbmRef       `xml:"complianceManager"`
	PlacementSolver           pbmRef       `xml:"placementSolver"`
	ReplicationManager        pbmRef       `xml:"replicationManager"`
}

type pbmRetrieveRequest struct {
	XMLName xml.Name `xml:"urn:pbm PbmRetrieveServiceContent"`
	This    pbmThis  `xml:"urn:pbm _this"`
}

// pbmRetrieveResponse carries the content without an xsi:type, as the real
// server sends it: the declared type of returnval is the content itself.
type pbmRetrieveResponse struct {
	XMLName   xml.Name   `xml:"urn:pbm PbmRetrieveServiceContentResponse"`
	PBM       string     `xml:"xmlns:pbm,attr"`
	Returnval pbmContent `xml:"returnval"`
}

type pbmFetchResponse struct {
	XMLName   xml.Name   `xml:"urn:pbm FetchResponse"`
	PBM       string     `xml:"xmlns:pbm,attr"`
	Returnval pbmContent `xml:"returnval"`
}

// servePbm answers the one request above and leaves every other request on
// /pbm to the mux, which has no handler for it.
func (h *handler) servePbm(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != pbmPath || r.Method != http.MethodPost {
		return false
	}
	body, err := serve.Body(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return true
	}
	var retrieve pbmRetrieveRequest
	if decodeOperation(body, &retrieve) == nil {
		if retrieve.This.typ() != "PbmServiceInstance" || strings.TrimSpace(retrieve.This.Value) != "ServiceInstance" {
			return h.servePbmProfiles(w, r, body)
		}
		content := h.pbmContent()
		content.Type = ""
		anonymousCookieAt(w, pbmPath)
		encodeSOAP(w, http.StatusOK, &pbmRetrieveResponse{PBM: "urn:pbm", Returnval: content})
		return true
	}
	var req pbmFetchRequest
	if err := decodeOperation(body, &req); err != nil ||
		req.This.typ() != "PbmServiceInstance" || strings.TrimSpace(req.This.Value) != "ServiceInstance" ||
		len(req.Props) != 1 || strings.TrimSpace(req.Props[0]) != "content" {
		return h.servePbmProfiles(w, r, body)
	}
	anonymousCookieAt(w, pbmPath)
	encodeSOAP(w, http.StatusOK, &pbmFetchResponse{PBM: "urn:pbm", Returnval: h.pbmContent()})
	return true
}

func (h *handler) pbmContent() pbmContent {
	about := pbmAboutInfo{Name: "PBM", Version: "2.0"}
	if h.sim != nil && h.sim.Topology != nil {
		about.InstanceUUID = h.sim.Topology.InstanceUUID
	}
	return pbmContent{
		Type:                      "pbm:PbmServiceInstanceContent",
		AboutInfo:                 about,
		SessionManager:            pbmRef{"PbmSessionManager", "SessionManager"},
		CapabilityMetadataManager: pbmRef{"PbmCapabilityMetadataManager", "CapabilityMetadataManager"},
		ProfileManager:            pbmRef{"PbmProfileProfileManager", "ProfileManager"},
		ComplianceManager:         pbmRef{"PbmComplianceManager", "complianceManager"},
		PlacementSolver:           pbmRef{"PbmPlacementSolver", "placementSolver"},
		ReplicationManager:        pbmRef{"PbmReplicationManager", "ReplicationManager"},
	}
}
