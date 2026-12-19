package vsanhealth

import (
	"testing"

	vim25types "github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// A host registered again (a cluster's new generation after hosts come or
// go) replaces its old entry, and unregistering it leaves nothing.
func TestHostRegisteredAgainKeepsOneEntry(t *testing.T) {
	e := NewEnv(&topology.Topology{}, nil)
	ref := vim25types.ManagedObjectReference{Type: "HostSystem", Value: "host-1"}
	old, now := &topology.Host{Key: "esx01"}, &topology.Host{Key: "esx01"}
	cl := &topology.Cluster{Key: "cluster-01"}
	e.RegisterHost(ref, cl, old)
	e.RegisterHost(ref, cl, now)
	if len(e.hostRefs) != 1 || len(e.hosts) != 1 {
		t.Fatalf("%d reverse entries and %d hosts for one host", len(e.hostRefs), len(e.hosts))
	}
	if got := e.hostRefs[now]; got != ref {
		t.Fatalf("the host's reference is %v", got)
	}
	e.Unregister(vim25types.ManagedObjectReference{}, []vim25types.ManagedObjectReference{ref})
	if len(e.hostRefs) != 0 || len(e.hosts) != 0 {
		t.Fatalf("%d reverse entries and %d hosts left", len(e.hostRefs), len(e.hosts))
	}
}
