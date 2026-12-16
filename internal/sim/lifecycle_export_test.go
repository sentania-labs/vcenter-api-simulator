package sim

import (
	"github.com/vmware/govmomi/simulator"
)

// SetClusterLifecycleManaged sets lifecycleManaged on the model's own cluster
// object, as a value the model holds.
func SetClusterLifecycleManaged(s *Simulator, cluster int, value bool) {
	obj := s.Handler.(*handler).registry.Get(s.Clusters[cluster].Ref).(*simulator.ClusterComputeResource)
	obj.LifecycleManaged = &value
}
