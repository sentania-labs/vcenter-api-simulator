package control

import (
	"context"
	"maps"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

func TestResizeCannotSucceedOnReplacedInventory(t *testing.T) {
	sc := lively(t)
	sc.Auth.AnyLogin = true
	dir := t.TempDir()
	c := newCtl(t, sc, dir, "resize-cutover")
	old := c.applied()
	ref := old.sim.Clusters[0].VMs[0]
	server := httptest.NewServer(c)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	connect := func() *object.VirtualMachine {
		t.Helper()
		u, err := soap.ParseURL(server.URL + "/sdk")
		if err != nil {
			t.Fatal(err)
		}
		client, err := vim25.NewClient(ctx, soap.NewClient(u, true))
		if err != nil {
			t.Fatal(err)
		}
		if err := session.NewManager(client).Login(ctx, url.UserPassword("test-user", "placeholder")); err != nil {
			t.Fatal(err)
		}
		return object.NewVirtualMachine(client, ref)
	}
	resize := func(vm *object.VirtualMachine, cpus int32) error {
		task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: cpus})
		if err != nil {
			return err
		}
		return task.Wait(ctx)
	}
	readCPUs := func(vm *object.VirtualMachine) int32 {
		t.Helper()
		var props mo.VirtualMachine
		if err := vm.Properties(ctx, ref, []string{"config.hardware.numCPU"}, &props); err != nil {
			t.Fatal(err)
		}
		return props.Config.Hardware.NumCPU
	}
	vm := connect()
	if err := resize(vm, 6); err != nil {
		t.Fatal(err)
	}
	key := old.topo.Clusters()[0].Key
	number := old.topo.Clusters()[0].VMs[0].Index + 1
	for c.applied().sc.VMSizes(key)[number].CPUs != 6 {
		select {
		case <-ctx.Done():
			t.Fatal("first resize was not kept")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Hold the rebuild lock while an SDK request targets the old vCenter.
	// Previously the task could complete while its callback waited here.
	c.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- resize(vm, 8) }()
	var resizeErr error
	var completed bool
	select {
	case resizeErr = <-done:
		completed = true
	case <-time.After(250 * time.Millisecond):
	}
	next := clone(c.applied().sc)
	next.Defaults.Hosts++
	rebuilt, err := c.applyScenario(next, false)
	c.mu.Unlock()
	if err != nil || !rebuilt {
		t.Fatalf("rebuild: %v, %v", rebuilt, err)
	}
	if !completed {
		resizeErr = <-done
	}
	live := readCPUs(connect())
	var want int32 = 6
	if resizeErr == nil {
		want = 8
	} else {
		if !soap.IsSoapFault(resizeErr) {
			t.Fatalf("resize failed without a vCenter fault: %v", resizeErr)
		}
		if _, ok := soap.ToSoapFault(resizeErr).VimFault().(types.InvalidState); !ok {
			t.Fatalf("resize fault: %v", resizeErr)
		}
	}
	if live != want {
		t.Fatalf("replacement serves %d CPUs, want %d after resize result %v", live, want, resizeErr)
	}
	c.Close()
	again := newCtl(t, sc, dir, "resize-cutover")
	if got := again.applied().sc.VMSizes(key)[number].CPUs; got != int(want) {
		t.Fatalf("restart kept %d CPUs, want %d", got, want)
	}
}

// A VM a tool resized (a rightsizing action) stays that size: the
// controller keeps the size in the scenario, a restart builds the VM at
// it, and a changed scenario file that says nothing of it keeps it too.
func TestResizedVMStaysResized(t *testing.T) {
	sized := func() *scenario.Scenario {
		sc := lively(t)
		sc.Auth.AnyLogin = true
		sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", VMRoles: map[int]string{5: scenario.RoleUndersized}}}
		if err := sc.Validate(); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	dir := t.TempDir()
	c := newCtl(t, sized(), dir, "first")
	r := c.applied()
	refs := r.sim.Clusters[0]
	var ref types.ManagedObjectReference
	for i, vm := range refs.Cluster.VMs {
		if vm.Index == 4 {
			ref = refs.VMs[i]
		}
	}
	srv := httptest.NewServer(r.sim.Handler)
	defer srv.Close()
	u, _ := soap.ParseURL(srv.URL + "/sdk")
	u.User = nil
	ctx := context.Background()
	client, err := vim25.NewClient(ctx, soap.NewClient(u, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := session.NewManager(client).Login(ctx, url.UserPassword("vcf-ops", "any")); err != nil {
		t.Fatal(err)
	}
	vm := object.NewVirtualMachine(client, ref)
	task, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 4, MemoryMB: 8192})
	if err == nil {
		err = task.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	kept := func(c *Controller) scenario.VMSize {
		return c.applied().sc.VMSizes("dc-01/cluster-01")[5]
	}
	want := scenario.VMSize{CPUs: 4, MemoryMB: 8192, Role: scenario.RoleUndersized}
	for end := time.Now().Add(5 * time.Second); kept(c) != want && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if got := kept(c); got != want {
		t.Fatalf("the controller kept %+v", got)
	}
	if h := history(c); !strings.Contains(h, "A tool resized "+vmName(r.topo.Clusters()[0], 5)+" to 4 vCPUs and 8 GB.") {
		t.Errorf("history does not say what the tool did:\n%s", h)
	}
	c.Close()

	built := func(c *Controller) (int, int, int) {
		for _, vm := range c.applied().topo.Clusters()[0].VMs {
			if vm.Index == 4 {
				return vm.CPUs, vm.MemoryMB, vm.BuiltCPUs
			}
		}
		return 0, 0, 0
	}
	again := newCtl(t, sized(), dir, "first")
	if cpus, mem, base := built(again); cpus != 4 || mem != 8192 || base != 2 {
		t.Errorf("after a restart the VM is %d vCPUs %d MB, built for %d vCPUs", cpus, mem, base)
	}
	again.Close()

	// the scenario file changed, and says nothing of the VM's size
	changed := newCtl(t, sized(), dir, "second")
	if cpus, mem, _ := built(changed); cpus != 4 || mem != 8192 {
		t.Errorf("after the scenario file changed the VM is %d vCPUs %d MB", cpus, mem)
	}

	// the console gives the VM another role: it is built for that role,
	// and the size kept for its old one is forgotten
	must(t, changed, "rightsizing", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pins": map[int]string{5: scenario.RoleIdle}})
	if cpus, mem, base := built(changed); cpus != 2 || mem != 4096 || base != 2 {
		t.Errorf("after the VM became idle it is %d vCPUs %d MB, built for %d vCPUs", cpus, mem, base)
	}
	if left := changed.applied().sc.VMSizes("dc-01/cluster-01"); len(left) != 0 {
		t.Errorf("the size kept for the VM's old role is still there: %v", left)
	}
}

// vcsim takes any size. One the scenario cannot hold is not kept, and does
// not stop the sizes of the other VMs from being kept.
func TestSizeNoVMCanHaveIsNotKept(t *testing.T) {
	sc := lively(t)
	sc.Auth.AnyLogin = true
	c := newCtl(t, sc, t.TempDir(), "first")
	r := c.applied()
	refs := r.sim.Clusters[0]
	ref := func(n int) types.ManagedObjectReference {
		for i, vm := range refs.Cluster.VMs {
			if vm.Index == n-1 {
				return refs.VMs[i]
			}
		}
		t.Fatalf("no VM %d", n)
		return types.ManagedObjectReference{}
	}
	srv := httptest.NewServer(r.sim.Handler)
	defer srv.Close()
	u, _ := soap.ParseURL(srv.URL + "/sdk")
	u.User = nil
	ctx := context.Background()
	client, err := vim25.NewClient(ctx, soap.NewClient(u, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := session.NewManager(client).Login(ctx, url.UserPassword("vcf-ops", "any")); err != nil {
		t.Fatal(err)
	}
	resize := func(n int, cpus int32, memoryMB int64) {
		t.Helper()
		task, err := object.NewVirtualMachine(client, ref(n)).Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: cpus, MemoryMB: memoryMB})
		if err == nil {
			err = task.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	kept := func() map[int]scenario.VMSize { return c.applied().sc.VMSizes("dc-01/cluster-01") }
	settle := func(want map[int]scenario.VMSize) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); !maps.Equal(kept(), want) && time.Now().Before(end); {
			time.Sleep(10 * time.Millisecond)
		}
		if got := kept(); !maps.Equal(got, want) {
			t.Fatalf("the controller kept %v, want %v", got, want)
		}
	}
	resize(3, 8, 16384)
	settle(map[int]scenario.VMSize{3: {CPUs: 8, MemoryMB: 16384}})
	// VM 3 gets a size no VM can have: what was kept for it stays
	resize(3, 1000, 2)
	resize(5, 4, 8192)
	settle(map[int]scenario.VMSize{3: {CPUs: 8, MemoryMB: 16384}, 5: {CPUs: 4, MemoryMB: 8192}})
	// and one that never had a size kept gets none
	resize(7, 1000, 2)
	resize(9, 4, 8192)
	settle(map[int]scenario.VMSize{3: {CPUs: 8, MemoryMB: 16384}, 5: {CPUs: 4, MemoryMB: 8192}, 9: {CPUs: 4, MemoryMB: 8192}})
	if h := history(c); strings.Contains(h, "1000 vCPUs") || strings.Contains(h, "back to the size") {
		t.Errorf("history tells of a size that was not kept:\n%s", h)
	}
	if err := c.applied().sc.Validate(); err != nil {
		t.Errorf("the scenario with the kept sizes: %v", err)
	}
}
