package sim

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// resizeSim is a vCenter with an undersized VM (1) and an oversized VM (2)
// in its first cluster, a SOAP client for it, and a channel that hears of
// every resize a tool makes.
func resizeSim(t *testing.T) (*Simulator, *vim25.Client, chan struct{}) {
	t.Helper()
	sc := lifeScenario(t)
	sc.Defaults.Host.Threads = 32
	sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", VMRoles: map[int]string{1: scenario.RoleUndersized, 2: scenario.RoleOversized}}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	reg := registry.InMemory(sc.Seed)
	resized := make(chan struct{}, 16)
	s, err := New(Options{Topology: topology.Generate(sc, reg), Registry: reg, VMResized: func() { resized <- struct{}{} },
		Now: func() time.Time { return time.Date(2026, 11, 16, 15, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	srv := httptest.NewServer(s.Handler)
	t.Cleanup(srv.Close)
	u, _ := soap.ParseURL(srv.URL + "/sdk")
	u.User = nil
	ctx := context.Background()
	c, err := vim25.NewClient(ctx, soap.NewClient(u, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := session.NewManager(c).Login(ctx, url.UserPassword("user", "pass")); err != nil {
		t.Fatal(err)
	}
	return s, c, resized
}

// waitTask waits for the task a call started: waitTask(t, what)(call).
func waitTask(t *testing.T, what string) func(*object.Task, error) {
	return func(task *object.Task, err error) {
		t.Helper()
		if err == nil {
			err = task.Wait(context.Background())
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
}

func heard(t *testing.T, resized chan struct{}) {
	t.Helper()
	select {
	case <-resized:
	case <-time.After(5 * time.Second):
		t.Fatal("the controller was not told of the resize")
	}
}

func TestInventorySwapRefusesResizesOnOldSimulator(t *testing.T) {
	s, c, _ := resizeSim(t)
	ctx := context.Background()
	vm := object.NewVirtualMachine(c, s.Clusters[0].VMs[0])
	rejectResize := func() {
		t.Helper()
		_, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 8})
		if !soap.IsSoapFault(err) {
			t.Fatalf("expected an InvalidState SOAP fault, got %v", err)
		}
		if _, ok := soap.ToSoapFault(err).VimFault().(types.InvalidState); !ok {
			t.Fatalf("expected an InvalidState SOAP fault, got %v", soap.ToSoapFault(err).VimFault())
		}
	}
	resume := s.PauseVMResizes()
	rejectResize()
	waitTask(t, "unrelated reconfigure")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{Annotation: "test note"}))
	resume(false)
	waitTask(t, "resize after unsuccessful rebuild")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 6}))

	resume = s.PauseVMResizes()
	resume(true)
	rejectResize()
}

func TestResizeResponseFollowsRequestedVersion(t *testing.T) {
	s, _, _ := resizeSim(t)
	h := s.Handler.(*handler)
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("/sdk", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<Envelope><Body><ReconfigVM_TaskResponse><logicalSectorSize>512</logicalSectorSize></ReconfigVM_TaskResponse></Body></Envelope>")
	})
	ref := s.Clusters[0].VMs[0]
	body := fmt.Sprintf("<Envelope><Body><ReconfigVM_Task><_this type=%q>%s</_this><spec><numCPUs>6</numCPUs></spec></ReconfigVM_Task></Body></Envelope>", ref.Type, ref.Value)
	for _, version := range []string{"8.0.3.0", "9.0.0.0"} {
		req := httptest.NewRequest("POST", "/sdk", strings.NewReader(body))
		req.Header.Set("SOAPAction", "urn:vim25/"+version)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if contains := strings.Contains(w.Body.String(), "<logicalSectorSize>"); contains != (version == "9.0.0.0") {
			t.Errorf("vim %s client received sector field = %t", version, contains)
		}
	}
}

// VCF Operations' "Set CPU Count and Memory for VM" action snapshots the
// VM, shuts its guest down (it checks that VMware Tools are installed, and
// powers off only a VM without them), waits for it to be off, reconfigures
// it and powers it on again. The VM must
// then be that size everywhere a tool reads it, the simulator must report
// the size to keep, and the undersized VM's workload must fit its new size.
func TestToolResizesAnUndersizedVM(t *testing.T) {
	s, c, resized := resizeSim(t)
	refs := s.Clusters[0]
	ref := refs.VMs[0]
	if vm := refs.Cluster.VMs[0]; vm.Role != scenario.RoleUndersized || vm.Index != 0 {
		t.Fatalf("first VM is %s with role %q", vm.Name, vm.Role)
	}
	at := s.Env.Now()
	before := readPerformanceState(s.Life().as("")).sample(s.Topology.TelemetrySeed, at)[ref]
	if before.demand <= before.cpuCap || before.balloon == 0 {
		t.Fatalf("undersized VM before the resize: demand %d of %d MHz, balloon %d MB", before.demand, before.cpuCap, before.balloon)
	}

	ctx := context.Background()
	vm := object.NewVirtualMachine(c, ref)
	waitTask(t, "snapshot")(vm.CreateSnapshot(ctx, "VCF Operations rightsizing", "", false, false))
	var tools mo.VirtualMachine
	if err := property.DefaultCollector(c).RetrieveOne(ctx, ref, []string{"config.tools", "guest.toolsVersion"}, &tools); err != nil {
		t.Fatal(err)
	}
	if tools.Config.Tools == nil || tools.Config.Tools.ToolsVersion == 0 || tools.Guest.ToolsVersion == "" {
		t.Fatalf("no VMware Tools version: config.tools %+v, guest.toolsVersion %q", tools.Config.Tools, tools.Guest.ToolsVersion)
	}
	if err := vm.ShutdownGuest(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, err := vm.PowerState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if state == types.VirtualMachinePowerStatePoweredOff {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the guest did not shut down: %s", state)
		}
	}
	var off mo.VirtualMachine
	if err := property.DefaultCollector(c).RetrieveOne(ctx, ref, []string{"guest", "runtime"}, &off); err != nil {
		t.Fatal(err)
	}
	if off.Guest.GuestState != string(types.VirtualMachineGuestStateNotRunning) || off.Guest.ToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning) || off.Runtime.BootTime != nil {
		t.Errorf("shut down by a tool: guest %s, tools %s, boot %v", off.Guest.GuestState, off.Guest.ToolsRunningStatus, off.Runtime.BootTime)
	}
	waitTask(t, "reconfigure")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 4, MemoryMB: 8192}))
	heard(t, resized)
	waitTask(t, "power on")(vm.PowerOn(ctx))

	var got mo.VirtualMachine
	if err := property.DefaultCollector(c).RetrieveOne(ctx, ref, []string{"config.hardware", "summary.config", "runtime", "guest"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Guest.GuestState != "running" || got.Guest.ToolsRunningStatus != string(types.VirtualMachineToolsRunningStatusGuestToolsRunning) || got.Guest.IpAddress == "" {
		t.Errorf("powered on by a tool: guest %s, tools %s, address %q", got.Guest.GuestState, got.Guest.ToolsRunningStatus, got.Guest.IpAddress)
	}
	if got.Runtime.BootTime == nil || !got.Runtime.BootTime.Equal(s.Env.Now()) {
		t.Errorf("powered on by a tool at %v: boot time %v", s.Env.Now(), got.Runtime.BootTime)
	}
	hw, sum, rt := got.Config.Hardware, got.Summary.Config, got.Runtime
	if hw.NumCPU != 4 || hw.MemoryMB != 8192 || sum.NumCpu != 4 || sum.MemorySizeMB != 8192 {
		t.Errorf("configured %d vCPUs %d MB, summary %d vCPUs %d MB; want 4 and 8192", hw.NumCPU, hw.MemoryMB, sum.NumCpu, sum.MemorySizeMB)
	}
	if rt.MaxCpuUsage != 4*cpuMhz || rt.MaxMemoryUsage != 8192 || rt.PowerState != types.VirtualMachinePowerStatePoweredOn {
		t.Errorf("runtime: max %d MHz %d MB, %s", rt.MaxCpuUsage, rt.MaxMemoryUsage, rt.PowerState)
	}
	sizes := s.VMSizes()
	if len(sizes) != 1 || len(sizes["dc-01/cluster-01"]) != 1 || sizes["dc-01/cluster-01"][1] != (scenario.VMSize{CPUs: 4, MemoryMB: 8192, Role: scenario.RoleUndersized}) {
		t.Errorf("sizes to keep: %v", sizes)
	}
	if roleOf(s.Life().as(""), ref) != scenario.RoleUndersized {
		t.Error("the VM lost its role")
	}

	// over a whole day the VM now has room for what its guest asks for
	for h := 0; h < 24; h++ {
		w := readPerformanceState(s.Life().as("")).sample(s.Topology.TelemetrySeed, at.Add(time.Duration(h)*time.Hour))[ref]
		if w.cpuCap != 4*int64(cpuMhz) || w.memCap != 8192 {
			t.Fatalf("%02d:00 capacity %d MHz %d MB", h, w.cpuCap, w.memCap)
		}
		if w.demand*10 > w.cpuCap*9 || w.balloon != 0 || w.swapped != 0 || w.memory*10 > w.memCap*6 {
			t.Errorf("%02d:00 resized undersized VM: demand %d of %d MHz, memory %d of %d MB, balloon %d, swapped %d", h, w.demand, w.cpuCap, w.memory, w.memCap, w.balloon, w.swapped)
		}
		if w.demand < before.cpuCap*9/10 {
			t.Errorf("%02d:00 the guest's work shrank with the resize: demand %d MHz", h, w.demand)
		}
	}
}

// An oversized VM made smaller keeps its workload: the same MHz is a
// larger share of what it has. A reconfigure that leaves the size alone is
// not a resize.
func TestToolShrinksAnOversizedVM(t *testing.T) {
	s, c, resized := resizeSim(t)
	refs := s.Clusters[0]
	ref := refs.VMs[1]
	if vm := refs.Cluster.VMs[1]; vm.Role != scenario.RoleOversized {
		t.Fatalf("second VM is %s with role %q", vm.Name, vm.Role)
	}
	at := s.Env.Now()
	before := readPerformanceState(s.Life().as("")).sample(s.Topology.TelemetrySeed, at)[ref]
	ctx := context.Background()
	vm := object.NewVirtualMachine(c, ref)
	waitTask(t, "annotate")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{Annotation: "owner: finance"}))
	waitTask(t, "shrink")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 4, MemoryMB: 16384}))
	heard(t, resized)
	select {
	case <-resized:
		t.Error("the annotation was taken for a resize")
	default:
	}
	after := readPerformanceState(s.Life().as("")).sample(s.Topology.TelemetrySeed, at)[ref]
	if after.cpuCap*2 != before.cpuCap || after.memCap*2 != before.memCap {
		t.Fatalf("capacity %d MHz %d MB, was %d %d", after.cpuCap, after.memCap, before.cpuCap, before.memCap)
	}
	if d := after.cpu - before.cpu; d < -2 || d > 2 || after.memory != before.memory {
		t.Errorf("the workload changed with the size: %d MHz %d MB, was %d %d", after.cpu, after.memory, before.cpu, before.memory)
	}
	if s.VMSizes()["dc-01/cluster-01"][2] != (scenario.VMSize{CPUs: 4, MemoryMB: 16384, Role: scenario.RoleOversized}) {
		t.Errorf("sizes to keep: %v", s.VMSizes())
	}
	// back to the size it was built with: nothing left to keep
	waitTask(t, "grow back")(vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: topology.OversizedCPUs, MemoryMB: topology.OversizedMemoryMB}))
	heard(t, resized)
	if sizes := s.VMSizes(); len(sizes) != 0 {
		t.Errorf("sizes to keep after the VM is back to its built size: %v", sizes)
	}
}

// A VM built at a kept size (scenario vmSizes) has that size, and the
// workload of the size its role gives it.
func TestKeptSizeIsBuilt(t *testing.T) {
	sc := lifeScenario(t)
	sc.Defaults.Host.Threads = 32
	sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", VMRoles: map[int]string{1: scenario.RoleUndersized},
		VMSizes: map[int]scenario.VMSize{1: {CPUs: 4, MemoryMB: 8192, Role: scenario.RoleUndersized}}}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	s := lifeSim(t, sc, registry.InMemory(sc.Seed))
	refs := s.Clusters[0]
	vm := refs.Cluster.VMs[0]
	if vm.CPUs != 4 || vm.MemoryMB != 8192 || vm.BuiltCPUs != topology.VMCPUs || vm.BuiltMemoryMB != topology.VMMemoryMB {
		t.Fatalf("%s: %d vCPUs %d MB, built %d %d", vm.Name, vm.CPUs, vm.MemoryMB, vm.BuiltCPUs, vm.BuiltMemoryMB)
	}
	w := readPerformanceState(s.Life().as("")).sample(s.Topology.TelemetrySeed, s.Env.Now())[refs.VMs[0]]
	if w.cpuCap != 4*int64(cpuMhz) || w.demand*10 > w.cpuCap*9 || w.balloon != 0 {
		t.Errorf("kept size: demand %d of %d MHz, balloon %d", w.demand, w.cpuCap, w.balloon)
	}
	if len(s.VMSizes()["dc-01/cluster-01"]) != 1 {
		t.Errorf("the kept size is not reported to keep: %v", s.VMSizes())
	}
}

// taskErr is the error of a task a tool started, once the task has ended.
func taskErr(ctx context.Context, task *object.Task, err error) error {
	if err != nil {
		return err
	}
	return task.Wait(ctx)
}

// waitFor subscribes to single properties of a VM, runs do once the
// subscription has its first answer, and fails unless every property is
// then announced again. It returns only after do has: do runs beside the
// subscription, and whatever it still had in flight (the collector of a
// task it waits on) would otherwise meet a server the test has closed.
// do reports its error rather than failing the test, which only the test's
// own goroutine may do.
func waitFor(t *testing.T, c *vim25.Client, ref types.ManagedObjectReference, props []string, do func(context.Context) error) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// do keeps its own deadline: the subscription's context ends when the
	// leaves arrive, which is before do has finished.
	doCtx, doCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer doCancel()
	done := make(chan error, 1)
	got, first := map[string]any{}, true
	err := property.Wait(ctx, property.DefaultCollector(c), ref, props, func(changes []types.PropertyChange) bool {
		if first {
			first = false
			go func() { done <- do(doCtx) }()
			return false
		}
		for _, change := range changes {
			got[change.Name] = change.Val
		}
		return len(got) == len(props)
	})
	if !first {
		if doErr := <-done; doErr != nil {
			t.Fatalf("the action behind the subscription to %v: %v", props, doErr)
		}
	}
	if err != nil {
		t.Fatalf("subscribed to %v, heard of %v: %v", props, got, err)
	}
	return got
}

// A tool that subscribes to single properties (summary.config.numCpu, not
// summary.config) hears of the resize: vcsim passes a change up to a
// property's parents, never down to its leaves.
func TestResizeReachesLeafSubscriptions(t *testing.T) {
	s, c, _ := resizeSim(t)
	ref := s.Clusters[0].VMs[1]
	got := waitFor(t, c, ref, []string{
		"config.hardware.numCPU", "config.hardware.memoryMB",
		"summary.config.numCpu", "summary.config.memorySizeMB",
		"runtime.maxCpuUsage", "runtime.maxMemoryUsage",
		"summary.runtime.maxCpuUsage", "summary.runtime.maxMemoryUsage",
	}, func(ctx context.Context) error {
		task, err := object.NewVirtualMachine(c, ref).Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 4, MemoryMB: 16384})
		return taskErr(ctx, task, err)
	})
	for name, want := range map[string]int32{
		"config.hardware.numCPU": 4, "summary.config.numCpu": 4,
		"config.hardware.memoryMB": 16384, "summary.config.memorySizeMB": 16384,
		"runtime.maxCpuUsage": 4 * cpuMhz, "summary.runtime.maxCpuUsage": 4 * cpuMhz,
		"runtime.maxMemoryUsage": 16384, "summary.runtime.maxMemoryUsage": 16384,
	} {
		if got[name] != want {
			t.Errorf("%s announced as %v, want %d", name, got[name], want)
		}
	}
	// the resize is not a power change: the VM keeps its boot time
	var vm mo.VirtualMachine
	if err := property.DefaultCollector(c).RetrieveOne(context.Background(), ref, []string{"runtime"}, &vm); err != nil {
		t.Fatal(err)
	}
	if vm.Runtime.BootTime == nil || !vm.Runtime.BootTime.Before(s.Env.Now()) {
		t.Errorf("boot time after a resize: %v", vm.Runtime.BootTime)
	}
}

// A tool waiting on the guest of a VM it shuts down and powers on hears of
// it leaf by leaf, as it does when Activity powers a VM.
func TestToolPowerReachesLeafSubscriptions(t *testing.T) {
	s, c, _ := resizeSim(t)
	ref := s.Clusters[0].VMs[0]
	vm := object.NewVirtualMachine(c, ref)
	leaves := []string{"guest.guestState", "guest.toolsRunningStatus", "runtime.bootTime", "summary.quickStats.uptimeSeconds"}
	off := waitFor(t, c, ref, leaves[:2], vm.ShutdownGuest)
	if off["guest.guestState"] != string(types.VirtualMachineGuestStateNotRunning) || off["guest.toolsRunningStatus"] != string(types.VirtualMachineToolsRunningStatusGuestToolsNotRunning) {
		t.Errorf("shut down by a tool: %v", off)
	}
	on := waitFor(t, c, ref, leaves, func(ctx context.Context) error {
		task, err := vm.PowerOn(ctx)
		return taskErr(ctx, task, err)
	})
	if on["guest.guestState"] != "running" || on["summary.quickStats.uptimeSeconds"] != int32(0) {
		t.Errorf("powered on by a tool: %v", on)
	}
	if boot, ok := on["runtime.bootTime"].(time.Time); !ok || !boot.Equal(s.Env.Now()) {
		t.Errorf("powered on by a tool at %v: boot time announced as %v", s.Env.Now(), on["runtime.bootTime"])
	}
}

// Only a tool's power change shapes the VM here. Activity shapes the VMs it
// powers and adds itself: a VM it adds keeps the boot time it was built
// with.
func TestActivityPowerIsNotATools(t *testing.T) {
	s, _, _ := resizeSim(t)
	l := s.Life()
	key := s.Clusters[0].Cluster.Key
	name, _, err := l.AddVM(key, 1)
	if err != nil {
		t.Fatal(err)
	}
	obj := l.reg.Get(l.vms[key][name].ref).(*simulator.VirtualMachine)
	if boot := obj.Runtime.BootTime; boot == nil || !boot.Before(s.Env.Now()) || obj.Summary.QuickStats.UptimeSeconds == 0 {
		t.Errorf("a VM Activity added: boot time %v, up %d s", boot, obj.Summary.QuickStats.UptimeSeconds)
	}
}

// waitFor returns only once its action has ended, so that a test never
// closes its server under a call the action still has in flight (#107).
func TestWaitForJoinsItsAction(t *testing.T) {
	s, c, _ := resizeSim(t)
	ref := s.Clusters[0].VMs[1]
	var ended atomic.Bool
	waitFor(t, c, ref, []string{"config.hardware.numCPU"}, func(ctx context.Context) error {
		task, err := object.NewVirtualMachine(c, ref).Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: 4, MemoryMB: 16384})
		if err := taskErr(ctx, task, err); err != nil {
			return err
		}
		time.Sleep(300 * time.Millisecond) // the leaf has long arrived
		ended.Store(true)
		return nil
	})
	if !ended.Load() {
		t.Fatal("waitFor returned while its action was still running")
	}
}
