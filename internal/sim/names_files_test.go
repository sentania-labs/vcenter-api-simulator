package sim

import (
	"testing"

	"github.com/vmware/govmomi/simulator"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// A VM named for its datacenter keeps its .vmx file under the name it has
// within the datacenter, as its disk files do. vcsim draws a VM's MAC
// addresses from that path, so naming VMs for their datacenter moves no MAC
// address. Guest host names follow the VM's name, so no two VMs share one.
func TestVMFilesKeepTheShortNameWhenVMsAreNamedForTheirDatacenter(t *testing.T) {
	two := lifeScenario(t)
	two.Datacenters = append(two.Datacenters, scenario.Datacenter{Name: "dc-02", Clusters: 2})
	if err := two.Validate(); err != nil {
		t.Fatal(err)
	}
	s := lifeSim(t, two, registry.InMemory("names"))
	ctx := s.Life().as("")
	guests := map[string]string{}
	for _, refs := range s.Clusters {
		cl := refs.Cluster
		for i, vm := range cl.VMs {
			if vm.Name != cl.Datacenter.Name+"-"+vm.Short {
				t.Fatalf("VM %s is %q within its datacenter", vm.Name, vm.Short)
			}
			obj := s.Life().reg.Get(refs.VMs[i]).(*simulator.VirtualMachine)
			var vmx, guest string
			ctx.WithLock(obj, func() { vmx, guest = obj.Config.Files.VmPathName, obj.Guest.HostName })
			if want := "[" + cl.Datastore + "] " + vm.NamespaceUUID + "/" + vm.Short + ".vmx"; vmx != want {
				t.Errorf("VM %s has its .vmx at %q, want %q", vm.Name, vmx, want)
			}
			if want := "[" + cl.Datastore + "] " + vm.NamespaceUUID + "/" + vm.Short + ".vmdk"; "["+cl.Datastore+"] "+vm.Disks[0].Path != want {
				t.Errorf("VM %s has its first disk at %q, want %q", vm.Name, vm.Disks[0].Path, want)
			}
			if want := vm.Name + "." + cl.Domain(); guest != want {
				t.Errorf("VM %s has the guest host name %q, want %q", vm.Name, guest, want)
			}
			if other, ok := guests[guest]; ok {
				t.Errorf("%s and %s share the guest host name %s", other, vm.Name, guest)
			}
			guests[guest] = vm.Name
		}
	}
}
