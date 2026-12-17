package sim

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// A tool resizes a VM with ReconfigVM_Task, as VCF Operations' "Set CPU
// Count and Memory for VM" action does (after a snapshot and a power off
// when the action asks for them). vcsim sets the new size on the VM but
// announces only config.changeVersion and config.modified; vmRoles, a
// registry handler, sees that change, makes the rest of the VM agree with
// the new size and tells the controller, which keeps the size in the
// scenario (vmSizes) so that the VM stays resized.
//
// The workload stays what the VM's role made it for (vmRecord.built*):
// a VM given what its workload needs stops looking undersized, and an
// oversized VM made smaller uses a larger share of what it has.

// PauseVMResizes waits for accepted resizes and refuses new ones during a
// rebuild. The completion function keeps the replaced vCenter read-only for
// sizes while its in-flight requests drain.
func (s *Simulator) PauseVMResizes() func(replaced bool) {
	r := vmRecords(s.model.Service.Context)
	r.resizeGate.Lock()
	return func(replaced bool) {
		r.retired = replaced
		r.resizeGate.Unlock()
	}
}

// serveVMResize holds the resize gate through the asynchronous SDK task.
// The normal SDK still authenticates the request and creates the task.
func (h *handler) serveVMResize(w http.ResponseWriter, req *http.Request, body []byte) bool {
	if !bytes.Contains(body, []byte("ReconfigVM_Task")) {
		return false
	}
	var resize struct {
		XMLName xml.Name                     `xml:"ReconfigVM_Task"`
		This    types.ManagedObjectReference `xml:"_this"`
		Spec    struct {
			CPUs     int32 `xml:"numCPUs"`
			MemoryMB int64 `xml:"memoryMB"`
		} `xml:"spec"`
	}
	if err := decodeOperation(body, &resize); err != nil || (resize.Spec.CPUs == 0 && resize.Spec.MemoryMB == 0) {
		return false
	}
	roles := vmRecords(h.sim.model.Service.Context)
	roles.mu.RLock()
	rec := roles.m[resize.This]
	tracked := rec != nil && rec.cluster != ""
	roles.mu.RUnlock()
	if !tracked {
		return false
	}
	gate := &roles.resizeGate
	acquired := gate.TryRLock()
	if acquired && roles.retired {
		gate.RUnlock()
		acquired = false
	}
	if !acquired {
		// Let the SDK return its normal authentication fault for this request.
		cookie, err := req.Cookie(soap.SessionCookieName)
		if err != nil || !h.liveSOAPSession(cookie.Value) {
			return false
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><soapenv:Fault><faultcode>ServerFaultCode</faultcode><faultstring>The vCenter inventory is being replaced.</faultstring><detail><InvalidStateFault xmlns="urn:vim25" xsi:type="InvalidState"/></detail></soapenv:Fault></soapenv:Body></soapenv:Envelope>`))
		return true
	}

	handedOff := false
	defer func() {
		if !handedOff {
			gate.RUnlock()
		}
	}()
	resp := &bufferedResponse{header: w.Header()}
	h.mux.ServeHTTP(resp, req)
	if resp.status == 0 {
		resp.status = http.StatusOK
	}
	var result struct {
		Task types.ManagedObjectReference `xml:"Body>ReconfigVM_TaskResponse>returnval"`
	}
	if resp.status == http.StatusOK && xml.Unmarshal(resp.body.Bytes(), &result) == nil {
		if task, ok := h.registry.Get(result.Task).(*simulator.Task); ok {
			handedOff = true
			go func() {
				defer gate.RUnlock()
				task.Wait()
				// The task holds the VM lock through its update even if a
				// client cancels the task's visible state.
				h.registry.WithLock(&simulator.Context{}, resize.This, func() {})
			}()
		}
	}
	w.WriteHeader(resp.status)
	_, _ = w.Write(resp.body.Bytes())
	return true
}

func (r *vmRoles) PutObject(*simulator.Context, mo.Reference) {}
func (r *vmRoles) RemoveObject(_ *simulator.Context, ref types.ManagedObjectReference) {
	if ref.Type != "VirtualMachine" {
		return
	}
	r.mu.Lock()
	delete(r.m, ref)
	r.mu.Unlock()
}

// UpdateObject runs under the lock of the VM that changed, held by the task
// that changed it, so it changes the VM directly.
func (r *vmRoles) UpdateObject(ctx *simulator.Context, o mo.Reference, changes []types.PropertyChange) {
	if o.Reference().Type != "VirtualMachine" {
		return
	}
	// The simulator's own publications (Activity powering a VM off or on,
	// adding one, and this handler's) say the whole runtime, which
	// updateLife spells out leaf by leaf, runtime.powerState among them.
	// vcsim's power tasks and guest shutdown say the leaf alone: only those
	// are a tool's doing, and only those leave the VM to be shaped here.
	own := false
	for _, c := range changes {
		if c.Name == "runtime" {
			own = true
		}
	}
	for _, c := range changes {
		switch c.Name {
		case "config.changeVersion":
			r.reconfigured(ctx, o)
		case "runtime.powerState":
			if state, ok := c.Val.(types.VirtualMachinePowerState); ok && !own {
				r.powered(ctx, o, state)
			}
		}
	}
}

// reconfigured makes the rest of a VM agree with the size a tool gave it.
func (r *vmRoles) reconfigured(ctx *simulator.Context, o mo.Reference) {
	vm, ok := o.(*mo.VirtualMachine)
	if !ok || vm.Config == nil {
		return
	}
	cpus, memoryMB := int(vm.Config.Hardware.NumCPU), int(vm.Config.Hardware.MemoryMB)
	r.mu.Lock()
	rec := r.m[vm.Self]
	if rec == nil || (rec.cpus == cpus && rec.memoryMB == memoryMB) {
		r.mu.Unlock()
		return
	}
	rec.cpus, rec.memoryMB = cpus, memoryMB
	r.mu.Unlock()
	vm.Runtime.MaxCpuUsage = int32(cpus) * cpuMhz
	vm.Runtime.MaxMemoryUsage = int32(memoryMB)
	vm.Summary.Runtime = vm.Runtime
	vm.Summary.Config.NumCpu = int32(cpus)
	vm.Summary.Config.MemorySizeMB = int32(memoryMB)
	// through updateLife, which also tells the subscribers of a single
	// leaf (summary.config.numCpu, summary.runtime.maxCpuUsage): vcsim
	// passes a child's change up to its parents, not a parent's down. Not
	// the whole runtime, which would read as a power change above.
	updateLife(ctx, vm, []types.PropertyChange{
		{Name: "config.hardware.numCPU", Val: vm.Config.Hardware.NumCPU},
		{Name: "config.hardware.memoryMB", Val: vm.Config.Hardware.MemoryMB},
		{Name: "summary.config", Val: vm.Summary.Config},
		{Name: "runtime.maxCpuUsage", Val: vm.Runtime.MaxCpuUsage},
		{Name: "runtime.maxMemoryUsage", Val: vm.Runtime.MaxMemoryUsage},
		{Name: "summary.runtime", Val: vm.Summary.Runtime},
	})
	if r.resized != nil {
		// the controller takes its own lock, and may hold it while it waits
		// for this VM's
		go r.resized()
	}
}

// powered gives a VM a tool powered off or on the guest, runtime and quick
// stats Activity gives one (vcsim leaves the guest running when it powers
// a VM off, and keeps the old boot time when it powers one on). A rightsizing
// action powers the VM off and on around the resize.
func (r *vmRoles) powered(ctx *simulator.Context, o mo.Reference, state types.VirtualMachinePowerState) {
	rec, ok := recordOf(ctx, o.Reference())
	if !ok || rec.vm == nil {
		return
	}
	obj, ok := ctx.Map.Get(o.Reference()).(*simulator.VirtualMachine)
	if !ok {
		return
	}
	switch state {
	case types.VirtualMachinePowerStatePoweredOff:
		shapeOff(obj)
	case types.VirtualMachinePowerStatePoweredOn:
		now := time.Now
		if r.now != nil {
			now = r.now
		}
		shapeVM(obj, rec.vm.Cluster, rec.vm, now)
		boot := now().UTC()
		obj.Runtime.BootTime = &boot
		obj.Summary.Runtime = obj.Runtime
		obj.Summary.QuickStats.UptimeSeconds = 0
	default:
		return
	}
	// as Activity's setPower publishes it: every leaf a tool may be waiting
	// on (guest.guestState, guest.toolsRunningStatus, runtime.bootTime)
	updateLife(ctx, obj, append([]types.PropertyChange{
		{Name: "runtime", Val: obj.Runtime}, {Name: "summary", Val: obj.Summary}, {Name: "guest", Val: obj.Guest}, {Name: "guestHeartbeatStatus", Val: obj.GuestHeartbeatStatus},
	}, storageChanges(obj)...))
}

// VMSizes is the size of every VM that is no longer the size its role
// builds it with, by cluster key and VM number: what tools resized.
func (s *Simulator) VMSizes() map[string]map[int]scenario.VMSize {
	r, ok := s.model.Service.Context.Map.Get(roleRef).(*vmRoles)
	if !ok {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := map[string]map[int]scenario.VMSize{}
	for _, rec := range r.m {
		if rec.cluster == "" || (rec.cpus == rec.builtCPUs && rec.memoryMB == rec.builtMemoryMB) {
			continue
		}
		if out[rec.cluster] == nil {
			out[rec.cluster] = map[int]scenario.VMSize{}
		}
		size := scenario.VMSize{CPUs: rec.cpus, MemoryMB: rec.memoryMB}
		if rec.vm != nil {
			size.Role = rec.vm.Role
		}
		out[rec.cluster][rec.number] = size
	}
	return out
}
