package scenario

import (
	"errors"
	"fmt"
	"slices"
)

// ArchitectureNone is a cluster that uses NFS or iSCSI for its VMs.
const ArchitectureNone = "none"

// MinHostsFor is the number of hosts needed for the cluster's storage and HA.
func MinHostsFor(architecture string) int {
	if architecture == ArchitectureNone {
		return 2
	}
	return 3
}

func hostMinimumReason(architecture string) string {
	if architecture == ArchitectureNone {
		return "HA needs two hosts"
	}
	return "vSAN needs three hosts"
}

// ErrNoVSANSupport is the refusal at entry points that would serve a
// no-vSAN cluster before serving support is implemented.
var ErrNoVSANSupport = errors.New("clusters without vSAN are not supported yet")

// CheckServedArchitecture checks for the reserved no-vSAN setting before
// starting a server.
func (s *Scenario) CheckServedArchitecture() error {
	if where := s.noVSANArchitectureSetting(); where != "" {
		return fmt.Errorf("scenario: %s: architecture: %w", where, ErrNoVSANSupport)
	}
	return nil
}

func (s *Scenario) noVSANArchitectureSetting() string {
	for _, c := range s.Clusters {
		if c.Architecture == ArchitectureNone {
			return "clusters[" + c.Key + "]"
		}
	}
	if s.Defaults.Architecture == ArchitectureNone {
		return "defaults"
	}
	return ""
}

// VMDatastoreFreeSpace finds a datastore by name if it belongs to this
// cluster or is an NFS mount shared with it.
func (dc Datacenter) VMDatastoreFreeSpace(cluster, name string) (int64, bool) {
	for _, n := range dc.NFS {
		if n.Name == name && (len(n.Clusters) == 0 || slices.Contains(n.Clusters, cluster)) {
			return n.FreeSpace, true
		}
	}
	for _, storage := range dc.ISCSI {
		if storage.Cluster != cluster {
			continue
		}
		for _, lun := range storage.LUNs {
			if lun.Name == name {
				return lun.FreeSpace, true
			}
		}
	}
	return 0, false
}

// checkVMPlacement validates effective no-vSAN cluster settings after
// defaults and overrides are known. It also returns their keys for checking
// which clusters faults and slowness can target.
func (s *Scenario) checkVMPlacement() ([]string, error) {
	if s.noVSANArchitectureSetting() == "" {
		return nil, nil
	}
	var noVSAN []string
	for _, dc := range s.Datacenters {
		for n := 1; n <= dc.Clusters; n++ {
			key := ClusterKey(dc.Name, n)
			if s.IsRemoved(key) {
				continue
			}
			spec := s.Resolve(key, ClusterSpec{})
			if spec.Architecture != ArchitectureNone {
				continue
			}
			where := "scenario: clusters[" + key + "]"
			if len(spec.VMDatastores) == 0 {
				return nil, fmt.Errorf("%s: vmDatastores needs at least one datastore for a cluster without vSAN", where)
			}
			for _, name := range spec.VMDatastores {
				if _, ok := dc.VMDatastoreFreeSpace(key, name); !ok {
					return nil, fmt.Errorf("%s: vmDatastores: %q is not an NFS datastore or iSCSI LUN available to this cluster", where, name)
				}
			}
			if spec.StatsPrimary != nil && !*spec.StatsPrimary {
				return nil, fmt.Errorf("%s: statsPrimary: false requires vSAN", where)
			}
			noVSAN = append(noVSAN, key)
		}
	}
	return noVSAN, nil
}

func checkVSANTargets(where string, targets, noVSAN []string) error {
	for _, key := range noVSAN {
		if len(targets) == 0 || slices.Contains(targets, key) {
			return fmt.Errorf("%s: this setting requires vSAN, which %q does not have", where, key)
		}
	}
	return nil
}
