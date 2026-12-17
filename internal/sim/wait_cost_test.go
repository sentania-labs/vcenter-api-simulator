package sim_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// vcsim's wait loop re-collected every filter for every update it took,
// once per filter, and looked at the deadline only between rounds. With
// Orchestrator's three filters (run 8), one rename of a VM in none of its
// views held a maxWaitSeconds 3 wait for 7 s and twenty for minutes.

// orchestratorInventoryTypes is the propSet of Orchestrator's third filter
// (run 8): every type, all=true.
var orchestratorInventoryTypes = strings.Fields(`LicenseAssignmentManager ClusterProfileManager Folder HostVFlashManager HttpNfcLease ComputeResource DirectPathProfileManager VStorageObjectManagerBase IpPoolManager HostVirtualNicManager HostPowerSystem VirtualMachineGuestCustomizationManager GuestAliasManager HostSystem LicenseManager HostPatchManager TaskManager FileManager HostImageConfigManager Datacenter HostProfileManager CertificateManager VirtualMachineProvisioningChecker HostSpecificationManager MessageBusProxy FailoverClusterManager HostServiceSystem DistributedVirtualSwitch SearchIndex HostCacheConfigurationManager OverheadMemoryManager HostStorageSystem HostDirectoryStore HostFirmwareSystem HostGraphicsManager SessionManager ResourcePlanningManager GuestFileManager HealthUpdateManager HostCpuSchedulerSystem PropertyFilter HostActiveDirectoryAuthentication DiagnosticManager VsanUpgradeSystem HostKernelModuleSystem Profile HostAuthenticationManager GuestWindowsRegistryManager HostNvdimmSystem InventoryView TransitGateway VirtualizationManager HostAutoStartManager ProfileManager ListView ResourcePool View EventHistoryCollector HostSnmpSystem ServiceManager CryptoManagerHost VirtualMachineCompatibilityChecker IscsiManager ClusterEVCManager ExtensibleManagedObject CryptoManagerHostKMS PerformanceManager HostMemorySystem VirtualMachineSnapshot HostLocalAccountManager HostAuthenticationStore HostHealthStatusSystem OptionManager HostFirewallSystem HostPciPassthruSystem HostVsanInternalSystem HostDateTimeSystem HostDatastoreBrowser UserDirectory ScheduledTaskManager TenantTenantManager CryptoManager ClusterProfile CustomFieldsManager DatastoreNamespaceManager HostVsanSystem HostDatastoreSystem StorageResourceManager FailoverClusterConfigurator EnvironmentBrowser ScheduledTask ManagedObject HostProfile HostDiagnosticSystem HostVMotionSystem HistoryCollector PropertyCollector GuestOperationsManager DistributedVirtualPortgroup ProfileComplianceManager ServiceInstance LocalizationManager VmwareDistributedVirtualSwitch HostLocalAuthentication ManagedEntity HostVStorageObjectManager OpaqueNetwork CustomizationSpecManager SimpleCommand ViewManager GuestAuthManager SiteInfoManager StorageQueryManager OvfManager HostNetworkSystem ManagedObjectView Datastore CryptoManagerKmip AuthorizationManager VirtualDiskManager TaskHistoryCollector HostCertificateManager EventManager IoFilterManager ContainerView HostAssignableHardwareManager HostBootDeviceSystem ClusterComputeResource StoragePod HostEsxAgentHostManager VirtualApp VcenterVStorageObjectManager Alarm ExtensionManager Network GuestProcessManager HostAccessManager AlarmManager DistributedVirtualSwitchManager`)

// waitAnswer is one WaitForUpdatesEx answer as a test reads it.
type waitAnswer struct {
	version   string
	truncated bool
	none      bool
	elapsed   time.Duration
	set       *types.UpdateSet
}

// within is how long a wait may take before a test fails it. On an ordinary
// build that is d, the speed check. The race detector's instrumentation
// slows the server several times over, so under it what a wait answers is
// still checked but its time only against a watchdog: the waits these tests
// guard against ran for minutes (#108).
func within(d time.Duration) time.Duration {
	if raceEnabled {
		return waitWatchdog
	}
	return d
}

func waitFor(t *testing.T, c *vim25.Client, pc types.ManagedObjectReference, version string, maxWait int32) waitAnswer {
	t.Helper()
	a, err := tryWait(c, pc, version, maxWait)
	if err != nil {
		t.Fatalf("wait %q: %v", version, err)
	}
	return a
}

// waitWatchdog is how long past its own maxWaitSeconds a wait may run
// before its call is given up on.
const waitWatchdog = time.Minute

func tryWait(c soap.RoundTripper, pc types.ManagedObjectReference, version string, maxWait int32) (waitAnswer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(maxWait)*time.Second+waitWatchdog)
	defer cancel()
	start := time.Now()
	r, err := methods.WaitForUpdatesEx(ctx, c, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(maxWait), MaxObjectUpdates: 300}})
	a := waitAnswer{elapsed: time.Since(start)}
	if err != nil {
		return a, err
	}
	if r.Returnval == nil {
		a.none = true
		return a, nil
	}
	a.set = r.Returnval
	a.version = r.Returnval.Version
	a.truncated = r.Returnval.Truncated != nil && *r.Returnval.Truncated
	return a, nil
}

// orchestrator is Orchestrator's collector in run 8 while it looped: a VM
// view of 199 VMs of the first cluster, an empty Task view, and an
// inventory view of 37 objects, each behind an all=true filter, first set
// already read.
type orchestrator struct {
	*env
	pc      types.ManagedObjectReference
	vmView  types.ManagedObjectReference
	names   map[types.ManagedObjectReference]string
	version string
}

func startOrchestrator(t *testing.T) *orchestrator {
	t.Helper()
	sc := scenario.Phase1("wait-cost")
	sc.Datacenters[0].Clusters = 6
	sc.Defaults.Hosts = 8
	sc.Defaults.VMs.PerHost = scenario.IntPtr(25)
	e := startTopology(t, topology.Generate(sc, registry.InMemory(sc.Seed)))
	ctx := context.Background()
	c := e.client
	pcr, err := methods.CreatePropertyCollector(ctx, c, &types.CreatePropertyCollector{This: c.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	o := &orchestrator{env: e, pc: pcr.Returnval, names: map[types.ManagedObjectReference]string{}}
	p := &pagingEnv{env: e, pc: o.pc}
	filter := func(view types.ManagedObjectReference, name string, kinds ...string) {
		spec := types.PropertyFilterSpec{ObjectSet: []types.ObjectSpec{{Obj: view, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{SelectionSpec: types.SelectionSpec{Name: "traverseEntities"}, Type: "ListView", Path: "view"}}}}}
		for _, k := range kinds {
			spec.PropSet = append(spec.PropSet, types.PropertySpec{Type: k, All: types.NewBool(true)})
		}
		f, err := methods.CreateFilter(ctx, c, &types.CreateFilter{This: o.pc, PartialUpdates: true, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		o.names[f.Returnval] = name
	}
	o.vmView = p.listView(t, nil)
	taskView, invView := p.listView(t, nil), p.listView(t, nil)
	filter(o.vmView, "vm", "VirtualMachine")
	filter(taskView, "task", "Task")
	filter(invView, "inventory", orchestratorInventoryTypes...)

	p.modify(t, o.vmView, e.sim.Clusters[0].VMs[:199])
	m := view.NewManager(c)
	pick := func(kind string, n int) []types.ManagedObjectReference {
		v, err := m.CreateContainerView(ctx, c.ServiceContent.RootFolder, []string{kind}, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = v.Destroy(ctx) }()
		var objs []mo.ManagedEntity
		if err := v.Retrieve(ctx, []string{kind}, []string{"name"}, &objs); err != nil {
			t.Fatal(err)
		}
		var refs []types.ManagedObjectReference
		for _, obj := range objs {
			if len(refs) < n && obj.Self.Type == kind {
				refs = append(refs, obj.Self)
			}
		}
		return refs
	}
	inv := append([]types.ManagedObjectReference{c.ServiceContent.RootFolder}, e.sim.Clusters[0].Hosts...)
	for _, k := range []struct {
		kind string
		n    int
	}{{"Datastore", 10}, {"ClusterComputeResource", 6}, {"Folder", 4}, {"DistributedVirtualPortgroup", 5}, {"Datacenter", 1}, {"ResourcePool", 1}, {"Network", 1}} {
		inv = append(inv, pick(k.kind, k.n)...)
	}
	if len(inv) != 37 {
		t.Fatalf("inventory view has %d members, want 37", len(inv))
	}
	p.modify(t, invView, inv)

	// The first set: 0_1, 0_2, then the integer.
	version := ""
	for i := 0; ; i++ {
		a := waitFor(t, c, o.pc, version, 3)
		if a.none || i > 5 {
			t.Fatalf("first set at %q: %+v", version, a)
		}
		version = a.version
		if !a.truncated {
			break
		}
	}
	o.version = version
	return o
}

// objects lists the updates of one answer as filter/kind/object.
func (o *orchestrator) objects(a waitAnswer) []string {
	var out []string
	if a.set == nil {
		return nil
	}
	for _, f := range a.set.FilterSet {
		for _, u := range f.ObjectSet {
			out = append(out, fmt.Sprintf("%s/%s/%s", o.names[f.Filter], u.Kind, u.Obj.Value))
		}
	}
	return out
}

// Twenty renames of VMs in none of the views: the next wait answers
// nothing after its maxWaitSeconds, not minutes later.
func TestWaitCostUnrelatedRenames(t *testing.T) {
	o := startOrchestrator(t)
	for i := 0; i < 20; i++ {
		rename(t, o.client, o.sim.Clusters[5].VMs[i], fmt.Sprintf("wait-cost-%d", i))
	}
	a := waitFor(t, o.client, o.pc, o.version, 3)
	if !a.none || a.elapsed > within(3500*time.Millisecond) {
		t.Fatalf("wait after 20 unrelated renames: none %v after %v, want no returnval within 3.5 s: %v", a.none, a.elapsed, o.objects(a))
	}
	t.Logf("wait after 20 unrelated renames: no returnval after %v", a.elapsed.Round(time.Millisecond))
}

// A rename of a VM in the view arrives once, as a modify of that VM.
func TestWaitCostViewMemberRename(t *testing.T) {
	o := startOrchestrator(t)
	vm := o.sim.Clusters[0].VMs[7]
	rename(t, o.client, vm, "wait-cost-member")
	a := waitFor(t, o.client, o.pc, o.version, 3)
	// vcsim sends one modify entry per change of an object; vCenter
	// merges them (not changed here). Count objects and the name change.
	got := distinct(o.objects(a))
	want := []string{"vm/modify/" + vm.Value}
	if fmt.Sprint(got) != fmt.Sprint(want) || a.elapsed > within(3500*time.Millisecond) {
		t.Fatalf("after renaming a member: %v after %v, want %v within 3.5 s", got, a.elapsed, want)
	}
	t.Logf("member rename delivered after %v", a.elapsed.Round(time.Millisecond))
	if n := changes(a.set, vm, "name", "wait-cost-member"); n != 1 {
		t.Fatalf("the new name came %d times, want once", n)
	}
	if a := waitFor(t, o.client, o.pc, a.version, 1); !a.none {
		t.Fatalf("the rename came again: %v", o.objects(a))
	}
}

func changed(set *types.UpdateSet, obj types.ManagedObjectReference, name string, val any) bool {
	return changes(set, obj, name, val) > 0
}

// changes counts the changes of obj's name to val in set.
func changes(set *types.UpdateSet, obj types.ManagedObjectReference, name string, val any) int {
	n := 0
	for _, f := range set.FilterSet {
		for _, u := range f.ObjectSet {
			if u.Obj != obj {
				continue
			}
			for _, c := range u.ChangeSet {
				if c.Name == name && c.Val == val {
					n++
				}
			}
		}
	}
	return n
}

func distinct(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// A ModifyListView add enters the added VMs once and nothing else (#70).
func TestWaitCostListViewAdd(t *testing.T) {
	o := startOrchestrator(t)
	added := append(append([]types.ManagedObjectReference(nil), o.sim.Clusters[0].VMs[199:]...), o.sim.Clusters[1].VMs[:4]...)
	if _, err := methods.ModifyListView(context.Background(), o.client, &types.ModifyListView{This: o.vmView, Add: added}); err != nil {
		t.Fatal(err)
	}
	a := waitFor(t, o.client, o.pc, o.version, 3)
	var want []string
	for _, ref := range added {
		want = append(want, "vm/enter/"+ref.Value)
	}
	got := o.objects(a)
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) || a.elapsed > within(3500*time.Millisecond) {
		t.Fatalf("after adding %d VMs: %v after %v, want %v", len(added), got, a.elapsed, want)
	}
	if a := waitFor(t, o.client, o.pc, a.version, 1); !a.none {
		t.Fatalf("the add came again: %v", o.objects(a))
	}
}

// A change that lands around the deadline is in this answer or the next,
// once.
func TestWaitCostChangeAtDeadline(t *testing.T) {
	p := startPaging(t)
	view := p.listView(t, p.vms[:40])
	p.viewFilter(t, view, "ListView")
	version, _ := drain(t, p.client, p.pc, "")
	for i, at := range []time.Duration{2900 * time.Millisecond, 2980 * time.Millisecond, 3000 * time.Millisecond, 3020 * time.Millisecond} {
		vm := p.vms[i]
		name := fmt.Sprintf("wait-cost-deadline-%d", i)
		done := make(chan error, 1)
		go func() {
			time.Sleep(at)
			_, err := methods.Rename_Task(context.Background(), p.client, &types.Rename_Task{This: vm, NewName: name})
			done <- err
		}()
		seen := 0
		a := waitFor(t, p.client, p.pc, version, 3)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for {
			if !a.none {
				seen += changes(a.set, vm, "name", name)
				version = a.version
			}
			if a.none && seen > 0 {
				break
			}
			if a.elapsed > within(3500*time.Millisecond) {
				t.Fatalf("rename at %v: a wait took %v", at, a.elapsed)
			}
			if a.none {
				a = waitFor(t, p.client, p.pc, version, 1)
				if a.none {
					break
				}
				continue
			}
			a = waitFor(t, p.client, p.pc, version, 1)
		}
		if seen != 1 {
			t.Fatalf("rename at %v: delivered %d times, want once", at, seen)
		}
	}
}

// CancelWaitForUpdates ends a wait at once while the inventory changes:
// on main the round that took five unrelated renames ran for half a
// minute before the cancel was seen.
func TestWaitCostCancel(t *testing.T) {
	o := startOrchestrator(t)
	for i := 0; i < 5; i++ {
		rename(t, o.client, o.sim.Clusters[5].VMs[i], fmt.Sprintf("wait-cost-cancel-%d", i))
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = methods.CancelWaitForUpdates(context.Background(), o.client, &types.CancelWaitForUpdates{This: o.pc})
	}()
	a, err := tryWait(o.client, o.pc, o.version, 20)
	if err == nil || !soap.IsSoapFault(err) || a.elapsed > within(1500*time.Millisecond) {
		t.Fatalf("cancelled wait: %v after %v, want RequestCanceled within 1.5 s", err, a.elapsed)
	}
	if _, ok := soap.ToSoapFault(err).VimFault().(types.RequestCanceled); !ok {
		t.Fatalf("cancelled wait: %v, want RequestCanceled", err)
	}
}

// A filter whose ListView was destroyed reports ManagedObjectNotFound on
// the next wait that sees a create or change anywhere, as on main, with or
// without a traversal from the view.
func TestWaitCostDestroyedView(t *testing.T) {
	for _, traverse := range []bool{true, false} {
		t.Run(fmt.Sprintf("traversal=%v", traverse), func(t *testing.T) {
			p := startPaging(t)
			ctx := context.Background()
			view := p.listView(t, p.vms[:10])
			if traverse {
				p.viewFilter(t, view, "ListView")
			} else {
				if _, err := methods.CreateFilter(ctx, p.client, &types.CreateFilter{This: p.pc, Spec: types.PropertyFilterSpec{
					PropSet:   []types.PropertySpec{{Type: "ListView", PathSet: []string{"view"}}},
					ObjectSet: []types.ObjectSpec{{Obj: view}},
				}}); err != nil {
					t.Fatal(err)
				}
			}
			version, _ := drain(t, p.client, p.pc, "")
			if _, err := methods.DestroyView(ctx, p.client, &types.DestroyView{This: view}); err != nil {
				t.Fatal(err)
			}
			rename(t, p.client, p.vms[100], "wait-cost-unrelated")
			a, err := tryWait(p.client, p.pc, version, 3)
			if err == nil || !soap.IsSoapFault(err) {
				t.Fatalf("wait after the view was destroyed: %v (none %v after %v), want ManagedObjectNotFound", err, a.none, a.elapsed)
			}
			if f, ok := soap.ToSoapFault(err).VimFault().(types.ManagedObjectNotFound); !ok || f.Obj != view {
				t.Fatalf("wait after the view was destroyed: %v, want ManagedObjectNotFound for %s", err, view)
			}
		})
	}
}

// A ContainerView filter and a folder-traversal filter see a scripted
// series of creates, renames, moves and destroys as on main before this
// change (testdata/wait_cost_sequence.txt, recorded there).
func TestWaitCostContainerAndFolderSequence(t *testing.T) {
	reg := registry.InMemory("wait-cost-sequence")
	e := startOptions(t, sim.Options{Topology: topology.Generate(scenario.Phase1("wait-cost-sequence"), reg), Registry: reg})
	ctx := context.Background()
	c := e.client
	pcr, err := methods.CreatePropertyCollector(ctx, c, &types.CreatePropertyCollector{This: c.ServiceContent.PropertyCollector})
	if err != nil {
		t.Fatal(err)
	}
	pc := pcr.Returnval
	m := view.NewManager(c)
	cv, err := m.CreateContainerView(ctx, c.ServiceContent.RootFolder, []string{"VirtualMachine"}, true)
	if err != nil {
		t.Fatal(err)
	}
	names := map[types.ManagedObjectReference]string{}
	create := func(name string, spec types.PropertyFilterSpec) {
		f, err := methods.CreateFilter(ctx, c, &types.CreateFilter{This: pc, PartialUpdates: true, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		names[f.Returnval] = name
	}
	vmProps := types.PropertySpec{Type: "VirtualMachine", PathSet: []string{"name", "parent", "runtime.host"}}
	create("container", types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{vmProps},
		ObjectSet: []types.ObjectSpec{{Obj: cv.Reference(), Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	})
	create("folder", types.PropertyFilterSpec{
		PropSet: []types.PropertySpec{vmProps, {Type: "Folder", PathSet: []string{"name", "childEntity"}}},
		ObjectSet: []types.ObjectSpec{{Obj: c.ServiceContent.RootFolder, SelectSet: []types.BaseSelectionSpec{
			&types.TraversalSpec{SelectionSpec: types.SelectionSpec{Name: "folders"}, Type: "Folder", Path: "childEntity", SelectSet: []types.BaseSelectionSpec{&types.SelectionSpec{Name: "folders"}, &types.SelectionSpec{Name: "dcVM"}}},
			&types.TraversalSpec{SelectionSpec: types.SelectionSpec{Name: "dcVM"}, Type: "Datacenter", Path: "vmFolder", SelectSet: []types.BaseSelectionSpec{&types.SelectionSpec{Name: "folders"}}},
		}}},
	})

	var out []string
	version := ""
	record := func(step string) {
		perFilter := map[string][]string{}
		for {
			a := waitFor(t, c, pc, version, 1)
			if a.none {
				break
			}
			version = a.version
			for _, f := range a.set.FilterSet {
				for _, u := range f.ObjectSet {
					var props []string
					for _, ch := range u.ChangeSet {
						props = append(props, fmt.Sprintf("%s=%s", ch.Name, describe(ch.Val)))
					}
					sort.Strings(props)
					perFilter[names[f.Filter]] = append(perFilter[names[f.Filter]], fmt.Sprintf("%s %s %s", u.Kind, u.Obj.Value, strings.Join(props, " ")))
				}
			}
		}
		out = append(out, "== "+step)
		for _, name := range []string{"container", "folder"} {
			for _, line := range perFilter[name] {
				out = append(out, name+": "+line)
			}
		}
	}
	record("first set")

	finder := find.NewFinder(c)
	dc, err := finder.DefaultDatacenter(ctx)
	if err != nil {
		t.Fatal(err)
	}
	folders, err := dc.Folders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := folders.VmFolder.CreateFolder(ctx, "wait-cost-folder")
	if err != nil {
		t.Fatal(err)
	}
	record("create folder")

	key := e.cl().Cluster.Key
	if _, _, err := e.sim.Life().AddVM(key, 1); err != nil {
		t.Fatal(err)
	}
	record("add VM")

	vm := e.cl().VMs[0]
	rename(t, c, vm, "wait-cost-renamed")
	record("rename VM")

	task, err := sub.MoveInto(ctx, []types.ManagedObjectReference{vm})
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	record("move VM into folder")

	e.sim.Life().Balance(key, 2, 7)
	record("balance")

	if _, err := e.sim.Life().RemoveVM(key, 3); err != nil {
		t.Fatal(err)
	}
	record("remove VM")

	moved := object.NewVirtualMachine(c, vm)
	if off, err := moved.PowerOff(ctx); err != nil {
		t.Fatal(err)
	} else if err := off.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	destroy, err := moved.Destroy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := destroy.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	record("destroy moved VM")

	got := strings.Join(out, "\n") + "\n"
	path := filepath.Join("testdata", "wait_cost_sequence.txt")
	if os.Getenv("WAIT_COST_RECORD") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("update sequence differs from main's:\n%s", lineDiff(string(want), got))
	}
}

func describe(v any) string {
	switch v := v.(type) {
	case types.ManagedObjectReference:
		return v.Value
	case *types.ManagedObjectReference:
		if v == nil {
			return "<nil>"
		}
		return v.Value
	case string:
		return v
	case types.ArrayOfManagedObjectReference:
		var s []string
		for _, r := range v.ManagedObjectReference {
			s = append(s, r.Value)
		}
		return "[" + strings.Join(s, ",") + "]"
	case nil:
		return "<nil>"
	}
	return fmt.Sprintf("%T", v)
}

func lineDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	var b strings.Builder
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			fmt.Fprintf(&b, "line %d\n  main: %s\n  got:  %s\n", i+1, wl, gl)
		}
	}
	return b.String()
}
