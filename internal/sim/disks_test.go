package sim

import (
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
)

// More disks than the SCSI controller has units is an error from the
// build, not a panic.
func TestAttachDisksPastTheControllerIsAnError(t *testing.T) {
	disks := func(n int) []*topology.VDisk {
		out := make([]*topology.VDisk, n)
		for i := range out {
			out[i] = &topology.VDisk{}
		}
		return out
	}
	try := func(n int) (err error) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("%d disks panicked: %v", n, r)
			}
		}()
		var devices object.VirtualDeviceList
		scsi, err := devices.CreateSCSIController("pvscsi")
		if err != nil {
			t.Fatal(err)
		}
		devices = append(devices, scsi)
		_, err = attachDisks(devices, scsi.(types.BaseVirtualController), types.ManagedObjectReference{Type: "Datastore", Value: "ds-1"}, "ds", disks(n))
		return err
	}
	if err := try(scenario.MaxDisksPerVM); err != nil {
		t.Fatalf("%d disks: %v", scenario.MaxDisksPerVM, err)
	}
	for _, n := range []int{scenario.MaxDisksPerVM + 1, 32} {
		if err := try(n); err == nil || !strings.Contains(err.Error(), "at most 29 disks") {
			t.Errorf("%d disks: %v", n, err)
		}
	}
}
