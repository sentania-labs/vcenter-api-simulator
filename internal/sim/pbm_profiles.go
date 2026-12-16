package sim

import (
	"net/http"
	"regexp"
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
	XSIType     string       `xml:"xsi:type,attr"`
	Namespace   string       `xml:"xmlns,attr"`
	PBM         string       `xml:"xmlns:pbm,attr"`
	VIM25       string       `xml:"xmlns:vim25,attr"`
	Object      *smsFaultRef `xml:"vim25:object,omitempty"`
	PrivilegeID string       `xml:"vim25:privilegeId,omitempty"`
}

func pbmNotAuthenticated() *pbmFault {
	return &pbmFault{
		Code: "ServerFaultCode",
		Detail: pbmFaultDetail{Fault: pbmRuntimeFault{
			XSIType:     "vim25:NotAuthenticated",
			Namespace:   "urn:pbm",
			PBM:         "urn:pbm",
			VIM25:       "urn:vim25",
			Object:      &smsFaultRef{Type: "PbmProfileProfileManager", Value: "ProfileManager"},
			PrivilegeID: "StorageProfile.View",
		}},
	}
}

// pbmInvalidArgument is the fault the PBM API reference documents for
// PbmRetrieveContent with a profile id that does not exist. It is shaped like
// the captured NotAuthenticated fault with the type changed; no capture of it
// was made.
func pbmInvalidArgument() *pbmFault {
	f := pbmNotAuthenticated()
	f.Detail.Fault.XSIType = "vim25:InvalidArgument"
	f.Detail.Fault.Object, f.Detail.Fault.PrivilegeID = nil, ""
	return f
}

// servePbmProfiles answers the policy calls above, and reports false for any
// other request so that it stays unanswered.
func (h *handler) servePbmProfiles(w http.ResponseWriter, r *http.Request, body []byte) bool {
	var content pbmRetrieveContentRequest
	if decodeOperation(body, &content) == nil {
		return h.servePbmRetrieveContent(w, r, body, &content)
	}
	var req pbmQueryProfileRequest
	if err := decodeOperation(body, &req); err != nil ||
		req.This.typ() != "PbmProfileProfileManager" || strings.TrimSpace(req.This.Value) != "ProfileManager" ||
		strings.TrimSpace(req.ResourceType.Type) != "STORAGE" {
		rewind(r, body)
		return false
	}
	if !h.liveSession(storageSessionKey(body)) {
		h.logStorageRefusal(pbmPath, "PbmQueryProfile", body)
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
	case "DATA_SERVICE_POLICY":
		// the simulator models no storage policy components
		anonymousCookieAt(w, pbmPath)
		encodeSOAP(w, http.StatusOK, &pbmQueryProfileResponse{PBM: "urn:pbm"})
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

type pbmRetrieveContentRequest struct {
	XMLName    xml.Name `xml:"urn:pbm PbmRetrieveContent"`
	This       pbmThis  `xml:"urn:pbm _this"`
	ProfileIDs []struct {
		UniqueID string `xml:"urn:pbm uniqueId"`
	} `xml:"urn:pbm profileIds"`
}

// pbmProfileTime is the creation and update time of every policy: the
// simulator's policies do not change.
const pbmProfileTime = "2025-01-01T00:00:00.000Z"

// pbmCapabilityProfile has its elements in the order a real vCenter 9.1.1
// sends them.
type pbmCapabilityProfile struct {
	Type            string       `xml:"xsi:type,attr"`
	ProfileID       pbmProfileID `xml:"profileId"`
	Name            string       `xml:"name"`
	Description     string       `xml:"description"`
	CreationTime    string       `xml:"creationTime"`
	CreatedBy       string       `xml:"createdBy"`
	LastUpdatedTime string       `xml:"lastUpdatedTime"`
	LastUpdatedBy   string       `xml:"lastUpdatedBy"`
	ProfileCategory string       `xml:"profileCategory"`
	ResourceType    struct {
		ResourceType string `xml:"resourceType"`
	} `xml:"resourceType"`
	Constraints struct {
		Type        string `xml:"xsi:type,attr"`
		SubProfiles struct {
			Name       string `xml:"name"`
			Capability struct {
				ID struct {
					Namespace string `xml:"namespace"`
					ID        string `xml:"id"`
				} `xml:"id"`
				Constraint struct {
					PropertyInstance struct {
						ID    string `xml:"id"`
						Value struct {
							Type string `xml:"xsi:type,attr"`
							Text string `xml:",chardata"`
						} `xml:"value"`
					} `xml:"propertyInstance"`
				} `xml:"constraint"`
			} `xml:"capability"`
		} `xml:"subProfiles"`
	} `xml:"constraints"`
	GenerationID           string `xml:"generationId"`
	IsDefault              bool   `xml:"isDefault"`
	K8sCompliantName       string `xml:"k8sCompliantName"`
	OtherK8sCompliantNames string `xml:"otherK8sCompliantNames"`
}

type pbmRetrieveContentResponse struct {
	XMLName   xml.Name               `xml:"urn:pbm PbmRetrieveContentResponse"`
	PBM       string                 `xml:"xmlns:pbm,attr"`
	Returnval []pbmCapabilityProfile `xml:"returnval"`
}

var nonK8sName = regexp.MustCompile(`[^a-z0-9]+`)

func k8sName(name string) string {
	return strings.Trim(nonK8sName.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

func pbmProfile(p pbmPolicy) pbmCapabilityProfile {
	var c pbmCapabilityProfile
	c.Type = "pbm:PbmCapabilityProfile"
	c.ProfileID.UniqueID = p.ID
	c.Name, c.Description = p.Name, p.Description
	c.CreationTime, c.LastUpdatedTime = pbmProfileTime, pbmProfileTime
	c.CreatedBy, c.LastUpdatedBy = "Temporary user handle", "Temporary user handle"
	c.ProfileCategory = "REQUIREMENT"
	c.ResourceType.ResourceType = "STORAGE"
	c.Constraints.Type = "pbm:PbmCapabilitySubProfileConstraints"
	sp := &c.Constraints.SubProfiles
	sp.Name = "VSAN sub-profile"
	sp.Capability.ID.Namespace, sp.Capability.ID.ID = "VSAN", "hostFailuresToTolerate"
	pi := &sp.Capability.Constraint.PropertyInstance
	pi.ID = "hostFailuresToTolerate"
	pi.Value.Type, pi.Value.Text = "xsd:int", "1"
	c.GenerationID = "0"
	// Kubernetes names are reserved across the vCenter and the name alone can
	// repeat, so the id's first characters keep each one unique
	c.K8sCompliantName = k8sName(p.Name) + "-" + p.ID[:min(8, len(p.ID))]
	c.OtherK8sCompliantNames = c.K8sCompliantName + "-latebinding"
	return c
}

// servePbmRetrieveContent answers PbmRetrieveContent for ids of the
// simulator's own policies. An id it does not have gets the InvalidArgument
// fault of the API reference; a request with no id stays unanswered.
func (h *handler) servePbmRetrieveContent(w http.ResponseWriter, r *http.Request, body []byte, req *pbmRetrieveContentRequest) bool {
	if req.This.typ() != "PbmProfileProfileManager" || strings.TrimSpace(req.This.Value) != "ProfileManager" || len(req.ProfileIDs) == 0 {
		rewind(r, body)
		return false
	}
	// the session comes before the ids: nothing about the policies is
	// told to a caller that is not signed in
	anonymousCookieAt(w, pbmPath)
	if !h.liveSession(storageSessionKey(body)) {
		h.logStorageRefusal(pbmPath, "PbmRetrieveContent", body)
		querylog.Note(r, false, "", "")
		encodeSOAP(w, http.StatusInternalServerError, pbmNotAuthenticated())
		return true
	}
	have := map[string]pbmPolicy{}
	for _, p := range h.pbmPolicies() {
		have[p.ID] = p
	}
	resp := &pbmRetrieveContentResponse{PBM: "urn:pbm"}
	for _, id := range req.ProfileIDs {
		p, ok := have[strings.TrimSpace(id.UniqueID)]
		if !ok {
			querylog.Note(r, false, "", "")
			encodeSOAP(w, http.StatusInternalServerError, pbmInvalidArgument())
			return true
		}
		resp.Returnval = append(resp.Returnval, pbmProfile(p))
	}
	encodeSOAP(w, http.StatusOK, resp)
	return true
}
