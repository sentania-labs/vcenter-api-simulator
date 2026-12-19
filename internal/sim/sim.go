// Package sim builds a govmomi vcsim instance from a topology and merges the
// out-of-tree /vsanHealth handlers into it. The result is one http.Handler
// serving /sdk and /vsanHealth from one session store, with the identities
// the topology defines on both surfaces.
//
// The inventory is created through vcsim's own method handlers
// (CreateDatacenter, CreateClusterEx, AddHost_Task, CreateVM_Task) in
// registry serial order. Each creation step (including each local datastore)
// reserves its counter interval in the identity registry, so removals leave
// gaps and additions take fresh space instead of shifting survivors.
package sim

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/simulator/vpx"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/sentania/vcenter-api-simulator/internal/catalog"
	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/serve"
	"github.com/sentania/vcenter-api-simulator/internal/signon"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
	"github.com/sentania/vcenter-api-simulator/internal/vsanhealth"
)

//go:embed fixtures/vimService.wsdl
var vimServiceWSDL string

// evalLicenseProperties is how many properties vcsim's evaluation license
// has before any vCenter is made.
var evalLicenseProperties = len(simulator.EvalLicense.Properties)

// Options configure a Simulator.
type Options struct {
	Topology *topology.Topology
	Registry *registry.Registry
	// Now is the clock the Performance Service uses; nil means time.Now.
	Now func() time.Time
	// Username and Password, when Username is set, add one more accepted
	// login to Credentials. A convenience for callers with a single user.
	Username, Password string
	// Credentials are the accepted logins (name -> password). Empty means
	// any non-empty user name and password log in, as vcsim does.
	Credentials  map[string]string
	Authenticate func(string, string) bool
	UserRole     func(string) string
	// SessionTimeout is the idle timeout of a session; zero means never.
	SessionTimeout time.Duration
	// Certificate is the key pair the listener serves; the certificate-authority
	// read answers with its PEM.
	Certificate *serve.Certificate
	// Faults and Latency are the scenario's failure and latency knobs.
	Faults  []scenario.Fault
	Latency scenario.Latency
	// Conditions are the console's slowness and faults.
	Conditions []scenario.Condition
	// Licensing is how the vCenter presents its own licensing.
	Licensing scenario.Licensing
	// Issuer holds the key sign-on tokens are signed with; nil means one
	// kept in memory for the topology's seed.
	Issuer *signon.Issuer
	// Trust, when set, is the certificate the lookup service names as the
	// one to trust at the simulator's address, in place of the listener's
	// own: the certificate of a proxy that ends TLS in front of it.
	Trust *TrustSource
	// PublicAddress is the address tools use ("https://name:port"). The
	// vCenter's own settings name its sign-on services under it.
	PublicAddress string
	// ApplianceNetwork overrides the resolver and IPv4 address reported by appliance APIs.
	ApplianceNetwork ApplianceNetwork
	// LicenseManagerChanged is told when a tool registers, changes or
	// removes the "license managed by" marker. It is called from its own
	// goroutine, and reads the marker as it then stands with
	// Simulator.LicenseManager.
	LicenseManagerChanged func()
	// VMResized is told when a tool changed the vCPUs or memory of a VM
	// the simulator made, and reads the sizes as they then stand with
	// Simulator.VMSizes. It is called from its own goroutine.
	VMResized func()
}

// ClusterRefs are the MoRefs vcsim assigned to one cluster's objects.
type ClusterRefs struct {
	Cluster   *topology.Cluster
	Ref       types.ManagedObjectReference
	Datastore types.ManagedObjectReference
	Hosts     []types.ManagedObjectReference
	VMs       []types.ManagedObjectReference
}

// Simulator is a running in-process vCenter.
type Simulator struct {
	Topology *topology.Topology
	Catalog  *catalog.Catalog
	Env      *vsanhealth.Env
	// Handler serves /sdk, /vsanHealth and the service version documents.
	Handler http.Handler
	// Clusters are the MoRefs vcsim assigned, in topology order.
	Clusters []*ClusterRefs

	model    *simulator.Model
	server   *simulator.Server
	home     string // datastore directories
	tasks    *taskWaiter
	registry *registry.Registry

	// toolWrite is the first change a tool made that a rebuild does not
	// keep (see keptWrite), under writeMu.
	writeMu   sync.Mutex
	toolWrite string

	// closed is closed by Close, ending parked collector waits.
	closed    chan struct{}
	closeOnce sync.Once

	dcs   map[*topology.Datacenter]*dcRefs
	hosts map[*topology.Host]*simulator.HostSystem

	// life is the in-place operations of package life, made on first use.
	lifeOnce sync.Once
	life     *Life
	// gate is held by an edit made in place, and for reading by every
	// request but a wait for updates: while the edit runs no request takes
	// a reference from vcsim's counter or reads what it changes. A request
	// waits for the edit; it is not refused.
	gate sync.RWMutex
	// vmRefOffset and vmRefSpan are where a VM's own reference falls in the
	// range of references its creation takes, and how long that range is:
	// the same for every VM, and what lets a VM added while tools are
	// connected get the same reference again when the inventory is rebuilt.
	vmRefOffset, vmRefSpan int64
}

type dcRefs struct {
	ref                                       types.ManagedObjectReference
	dc                                        *simulator.Datacenter
	hostFolder, vmFolder, dsFolder, netFolder *simulator.Folder
	dvs                                       *simulator.DistributedVirtualSwitch
	pgs                                       map[string]*simulator.DistributedVirtualPortgroup
}

// New builds the inventory and starts the internal vcsim service.
func New(opts Options) (*Simulator, error) {
	if opts.Topology == nil {
		return nil, fmt.Errorf("sim: topology required")
	}
	for _, cl := range opts.Topology.Clusters() {
		if !cl.VSAN() {
			return nil, scenario.ErrNoVSANSupport
		}
	}
	network, err := opts.ApplianceNetwork.resolve()
	if err != nil {
		return nil, err
	}
	cat, err := catalog.Load()
	if err != nil {
		return nil, err
	}
	topo := opts.Topology
	// The embedded catalog is shared; only the per-instance copy may change.
	instanceCatalog := *cat
	cat = &instanceCatalog
	if v := topo.VCenterVersion; v.Version != "" {
		cat.About.Version, cat.About.Build, cat.About.ApiVersion, cat.About.FullName = v.Version, v.Build, v.APIVersion, v.FullName
		cat.About.PatchLevel = v.PatchLevel
		cat.About.LicenseVer = v.LicenseVersion()
		cat.VimServiceVersions = selectVimVersions(cat.VimServiceVersions, v.APIVersion)
		cat.VsanServiceVersions = selectVsanVersions(cat.VsanServiceVersions, v.APIVersion)
	}

	// vcsim appends this vCenter's product to its evaluation license, a
	// package variable, every time a vCenter is made: without this, each
	// rebuild in a process would list the product once more
	simulator.EvalLicense.Properties = simulator.EvalLicense.Properties[:evalLicenseProperties:evalLicenseProperties]
	content := vpx.ServiceContent
	content.About = aboutInfo(cat, topo)
	m := &simulator.Model{ServiceContent: content, RootFolder: vpx.RootFolder}
	if err := m.Create(); err != nil {
		if m.Service != nil {
			// the model made its temporary directory before it failed
			m.Remove()
		}
		return nil, fmt.Errorf("sim: create model: %w", err)
	}
	s := &Simulator{closed: make(chan struct{}), Topology: topo, Catalog: cat, model: m, registry: opts.Registry, dcs: map[*topology.Datacenter]*dcRefs{}, hosts: map[*topology.Host]*simulator.HostSystem{}}
	s.home, err = os.MkdirTemp("", "vcsimulator-")
	if err != nil {
		m.Remove()
		return nil, err
	}
	s.Env = vsanhealth.NewEnv(topo, cat)
	if opts.Now != nil {
		s.Env.Now = opts.Now
	}
	s.Env.Knobs = vsanhealth.NewKnobs(opts.Faults, opts.Latency, s.Env.Now)
	s.Env.Knobs.SetConditions(opts.Conditions)

	m.Service.RegisterEndpoints = true
	m.Service.Listen = &url.URL{Host: "127.0.0.1:0"}
	// vcsim's unauthenticated file routes stay off its mux, and every SOAP
	// call on every listener passes denyMethod; datastore files that vcsim
	// would place under the working directory go under this instance's own
	// temporary directory
	m.Service.NoFileRoutes = true
	// vcsim's own loopback listener gets the API listener's guard and
	// timeouts: no other path, no larger or deeper body
	m.Service.ConfigureServer = func(srv *http.Server) {
		srv.Handler = serve.Guard(srv.Handler)
		serve.Limit(srv)
	}
	m.Service.Context.Map.Handler = denyMethod
	m.Service.Context.Map.HandlerFaultString = faultString
	m.Service.Context.Map.FileRoot = s.home
	// a wait's rounds read the inventory as requests do, so an edit made in
	// place (which holds the gate) is not read part made
	m.Service.Context.Map.RoundGate = s.gate.RLocker()
	creds := opts.Credentials
	if opts.Username != "" {
		// Fold the single user into a copy of the map (the caller's stays
		// untouched); installAuth turns the map into vcsim's login check.
		creds = map[string]string{opts.Username: opts.Password}
		for n, p := range opts.Credentials {
			creds[n] = p
		}
	}
	collector := &propertyCollector{closed: s.closed}
	collector.Self = m.ServiceContent.PropertyCollector
	m.Service.Context.Map.Put(collector)
	index := m.Service.Context.Map.Get(*m.ServiceContent.SearchIndex).(*simulator.SearchIndex)
	m.Service.Context.Map.Put(&searchIndex{SearchIndex: index})
	ownSettings(m)
	installAuth(m, creds, opts.Authenticate, 0)
	am := m.Service.Context.Map.Get(*m.ServiceContent.AuthorizationManager).(*simulator.AuthorizationManager)
	m.Service.Context.Map.Put(&authorization{AuthorizationManager: am, role: opts.UserRole})
	if err := s.build(); err != nil {
		s.Close()
		return nil, err
	}
	// only now: building the inventory reconfigures nothing a tool did
	records := vmRecords(m.Service.Context)
	records.resized, records.now = opts.VMResized, s.Env.Now
	m.Service.Context.Map.AddHandler(records)
	installLegacyImageManager(m.Service.Context)
	m.Service.Context.Map.Put(&resourceModel{ManagedObjectReference: types.ManagedObjectReference{Type: "DataProviderResourceModel", Value: "ResourceModel"}})
	s.server = m.Service.NewServer()
	signOnSettings(m, opts.PublicAddress)
	vsanhealth.Install(m.Service, s.Env)
	h := &handler{mux: m.Service.ServeMux, cat: cat, env: s.Env, role: opts.UserRole, registry: m.Service.Context.Map, rest: restSessions{tokens: map[string]restSession{}, credentials: creds, check: opts.Authenticate, registry: m.Service.Context.Map, catalog: cat, publicAddress: opts.PublicAddress, network: network}, license: *newLicenseSessions(creds, opts.Authenticate), tls: opts.Certificate}
	h.timeout.Store(int64(opts.SessionTimeout))
	h.reapKick, h.reaped = make(chan struct{}, 1), make(chan struct{})
	h.rest.timeout = &h.timeout
	h.rest.access = &h.accessMu
	h.license.timeout = &h.timeout
	h.sim, h.trust, h.managerChanged = s, opts.Trust, opts.LicenseManagerChanged
	if h.issuer = opts.Issuer; h.issuer == nil {
		h.issuer = signon.Open("", topo.Seed)
	}
	h.rest.bearer = h.bearerUser
	h.rest.exchange = h.exchangeToken
	s.Handler = h
	go h.reapLoop(s.closed)
	s.SetLicensing(opts.Licensing)
	return s, nil
}

// Close ends attached stats streams, stops the internal server, and removes
// vcsim's temporary files.
func (s *Simulator) Close() {
	// Parked collector waits answer first: the server's Close waits for
	// every request in flight.
	s.closeOnce.Do(func() { close(s.closed) })
	if h, ok := s.Handler.(*handler); ok {
		h.rest.closeStats()
		// the sweep sends vcsim a Logout: let one in progress finish
		<-h.reaped
	}
	if s.server != nil {
		s.server.Close()
	}
	// an edit made in place finishes before the inventory goes; one that
	// had not started sees the simulator closed and does nothing
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.model != nil {
		s.model.Remove()
	}
	if s.home != "" {
		os.RemoveAll(s.home)
	}
}

// Cluster returns the refs of a cluster by key.
func (s *Simulator) Cluster(key string) *ClusterRefs {
	for _, c := range s.Clusters {
		if c.Cluster.Key == key {
			return c
		}
	}
	return nil
}

func aboutInfo(cat *catalog.Catalog, topo *topology.Topology) types.AboutInfo {
	a := vpx.ServiceContent.About
	a.FullName = cat.About.FullName
	a.Version = cat.About.Version
	a.Build = cat.About.Build
	a.ApiVersion = cat.About.ApiVersion
	a.PatchLevel = cat.About.PatchLevel
	a.OsType = cat.About.OsType
	a.ProductLineId = cat.About.ProductLine
	a.LicenseProductName = cat.About.LicenseName
	a.LicenseProductVersion = cat.About.LicenseVer
	a.InstanceUuid = topo.InstanceUUID
	return a
}

// step is one inventory creation, ordered by registry serial.
type step struct {
	serial int
	order  int
	run    func() error
	// host and vm mark the steps that create one, with their cluster
	host, vm string
}

// hostsFirst moves host steps of a cluster ahead of its first VM step
// until enough hosts exist for vSAN to place a VM (three, or every host
// the cluster has when it has fewer). A cluster whose hosts were replaced
// keeps its VMs, and their serials are older than every new host's, so in
// plain serial order a VM would come before the hosts it needs. Each step
// still runs inside its own reserved range (or, new, above every reserved
// one), so the order changes no identity; a build that already had the
// hosts first is unchanged.
func hostsFirst(steps []step) []step {
	total, have := map[string]int{}, map[string]int{}
	for _, st := range steps {
		if st.host != "" {
			total[st.host]++
		}
	}
	for i := 0; i < len(steps); i++ {
		st := steps[i]
		if st.host != "" {
			have[st.host]++
			continue
		}
		cl := st.vm
		if cl == "" {
			continue
		}
		for j := i + 1; j < len(steps) && have[cl] < min(3, total[cl]); j++ {
			if steps[j].host != cl {
				continue
			}
			h := steps[j]
			copy(steps[i+1:j+1], steps[i:j])
			steps[i] = h
			have[cl]++
			i++
		}
	}
	return steps
}

// runReserved runs fn inside the vcsim counter interval reserved for serial,
// or past MorefHigh if serial has no reservation yet (recording it).
func (s *Simulator) runReserved(ctx *simulator.Context, serial int, fn func() error) error {
	if s.registry == nil {
		return fn()
	}
	reserved, known := s.registry.MorefRange(serial)
	start, err := counter(ctx)
	if err != nil {
		return err
	}
	target := start
	if known {
		target = reserved.Start
	} else if high := s.registry.MorefHigh(); high > target {
		target = high
	}
	if err := setCounter(ctx, target); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	end, err := counter(ctx)
	if err != nil {
		return err
	}
	if known && end > reserved.End {
		return fmt.Errorf("sim: inventory step %d exceeds its reserved identity range", serial)
	}
	if !known {
		s.registry.SetMorefRange(serial, registry.MorefRange{Start: target, End: end})
	}
	// a reserved range below where the counter was (Activity's alarms, made
	// after the build) leaves it where it was, past every reference made
	if end < start {
		if err := setCounter(ctx, start); err != nil {
			return err
		}
	}
	return nil
}

// builds reports whether this build makes the entity of a serial: one of
// its steps, or an old snapshot that already has a serial.
func (s *Simulator) builds(steps []step) func(serial int) bool {
	made := make(map[int]bool, len(steps))
	for _, st := range steps {
		made[st.serial] = true
	}
	for _, dc := range s.Topology.Datacenters {
		for _, cl := range dc.Clusters {
			for _, vm := range cl.VMs {
				if key := "snapshot/" + vm.Key; vm.Role == scenario.RoleOldSnapshot && s.registry.Has(key) {
					made[s.registry.Serial(key)] = true
				}
			}
		}
	}
	return func(serial int) bool { return made[serial] }
}

// takeReservedOldSnapshot creates a VM's old snapshot inside its own
// reserved registry range so its MoRef stays stable across restarts.
func (s *Simulator) takeReservedOldSnapshot(ctx *simulator.Context, obj *simulator.VirtualMachine, vm *topology.VM) error {
	if vm.Role != scenario.RoleOldSnapshot {
		return nil
	}
	if s.registry == nil {
		return s.takeOldSnapshot(ctx, obj, vm)
	}
	serial := s.registry.Serial("snapshot/" + vm.Key)
	return s.runReserved(ctx, serial, func() error {
		return s.takeOldSnapshot(ctx, obj, vm)
	})
}

// build creates the inventory in serial order.
func (s *Simulator) build() error {
	ctx := s.model.Service.Context
	s.tasks = newTaskWaiter(ctx)
	defer func() {
		ctx.Map.RemoveHandler(s.tasks)
		s.tasks = nil
	}()
	var steps []step
	// Registries predating reservations created every local datastore during
	// its host step, even when its device serial was allocated much later.
	legacyOrder := s.registry == nil || s.registry.MorefHigh() == 0
	nfsRefs := map[string]*simulator.Datastore{}
	iscsiRefs := map[string]*simulator.Datastore{}
	for _, dc := range s.Topology.Datacenters {
		dc := dc
		steps = append(steps, step{serial: dc.Serial, order: dc.Serial, run: func() error { return s.createDatacenter(ctx, dc) }})
		for _, n := range dc.NFS {
			n := n
			steps = append(steps, step{serial: n.Serial, order: n.Serial, run: func() error {
				ds, err := s.createNFS(ctx, dc, n)
				if err == nil {
					nfsRefs[n.UUID] = ds
				}
				return err
			}})
		}
		for _, st := range dc.ISCSI {
			for _, lun := range st.LUNs {
				lun := lun
				steps = append(steps, step{serial: lun.Serial, order: lun.Serial, run: func() error {
					ds, err := s.createISCSIDatastore(ctx, dc, lun)
					if err == nil {
						iscsiRefs[lun.UUID] = ds
					}
					return err
				}})
			}
		}
		for _, cl := range dc.Clusters {
			refs := &ClusterRefs{Cluster: cl}
			s.Clusters = append(s.Clusters, refs)
			steps = append(steps, s.clusterSteps(ctx, refs, legacyOrder)...)
		}
	}
	if s.registry != nil {
		if _, err := s.registry.Repair(s.builds(steps)); err != nil {
			return err
		}
	}
	sort.SliceStable(steps, func(i, j int) bool { return steps[i].order < steps[j].order })
	for _, st := range hostsFirst(steps) {
		if err := s.runReserved(ctx, st.serial, st.run); err != nil {
			return err
		}
	}
	if err := s.finishClusters(ctx, s.Clusters, nil); err != nil {
		return err
	}
	// Leave the vcsim counter past every reserved range so runtime creations
	// (such as Activity adding VMs) never land inside an earlier reservation.
	if s.registry != nil {
		cur, err := counter(ctx)
		if err != nil {
			return err
		}
		if high := s.registry.MorefHigh(); high > cur {
			if err := setCounter(ctx, high); err != nil {
				return err
			}
		}
	}
	for _, dc := range s.Topology.Datacenters {
		for _, nfs := range dc.NFS {
			s.mountNFS(ctx, dc, nfs, nfsRefs[nfs.UUID])
		}
		for _, st := range dc.ISCSI {
			s.mountISCSI(ctx, st, iscsiRefs)
		}
	}
	for key, ds := range nfsRefs {
		iscsiRefs[key] = ds
	}
	s.installStoragePerformance(iscsiRefs)
	s.learnVMRefSpan(s.Clusters)
	s.forgetBuildTasks(ctx)
	return nil
}

// clusterSteps are the creation steps of one cluster: the cluster, each
// host and each of its local datastores, and each VM, by serial.
func (s *Simulator) clusterSteps(ctx *simulator.Context, refs *ClusterRefs, legacyOrder bool) []step {
	cl := refs.Cluster
	steps := []step{{serial: cl.Serial, order: cl.Serial, run: func() error { return s.createCluster(ctx, refs) }}}
	for _, h := range cl.Hosts {
		h := h
		steps = append(steps, step{serial: h.Serial, order: h.Serial, run: func() error { return s.createHost(ctx, refs, h) }, host: cl.Key})
		for _, d := range h.Devices {
			d := d
			if d.Claimed {
				continue
			}
			order := d.Serial
			if legacyOrder {
				order = h.Serial
			}
			steps = append(steps, step{serial: d.Serial, order: order, run: func() error { return s.createLocalDatastore(ctx, refs, h, d) }})
		}
	}
	for _, vm := range cl.VMs {
		vm := vm
		// VMs are created in their own serial order on whichever of
		// the cluster's hosts exist at that point, so adding hosts
		// never reorders VM creation (and so never changes a VM's
		// MoRef); finishCluster then moves each VM to the host the
		// topology places it on
		steps = append(steps, step{serial: vm.Serial, order: vm.Serial, run: func() error { return s.createVM(ctx, refs, vm) }, vm: cl.Key})
	}
	return steps
}

// finishClusters completes clusters whose steps have run: the references
// in topology order, the old snapshots of the VMs made (all, when made is
// nil) and finishCluster.
func (s *Simulator) finishClusters(ctx *simulator.Context, clusters []*ClusterRefs, made func(*topology.VM) bool) error {
	// Old snapshots get their own reserved identity ranges outside each VM's
	// range, so enabling oldSnapshots never overflows an existing VM's range
	// and snapshot MoRefs stay stable across restarts even after Activity
	// adds or removes VMs.
	for _, refs := range clusters {
		// Creation follows serial order; a re-added object can have a later
		// serial than objects that follow it in topology order.
		hosts := make(map[string]types.ManagedObjectReference)
		for _, ref := range refs.Hosts {
			hosts[ctx.Map.Get(ref).(*simulator.HostSystem).Name] = ref
		}
		for i, h := range refs.Cluster.Hosts {
			refs.Hosts[i] = hosts[h.Name]
		}
		vms := make(map[string]types.ManagedObjectReference)
		for _, ref := range refs.VMs {
			vms[ctx.Map.Get(ref).(*simulator.VirtualMachine).Name] = ref
		}
		for i, vm := range refs.Cluster.VMs {
			refs.VMs[i] = vms[vm.Name]
			if vm.Role == scenario.RoleOldSnapshot && (made == nil || made(vm)) {
				obj := ctx.Map.Get(refs.VMs[i]).(*simulator.VirtualMachine)
				if err := s.takeReservedOldSnapshot(ctx, obj, vm); err != nil {
					return err
				}
			}
		}
		s.finishCluster(ctx, refs)
	}
	return nil
}

// learnVMRefSpan reads, from the first built VM that has a reservation,
// where a VM's own reference falls in the range its creation takes.
func (s *Simulator) learnVMRefSpan(clusters []*ClusterRefs) {
	if s.vmRefSpan > 0 {
		return
	}
	for _, refs := range clusters {
		if len(refs.VMs) == 0 || s.registry == nil {
			continue
		}
		if rng, ok := s.registry.MorefRange(refs.Cluster.VMs[0].Serial); ok {
			s.vmRefOffset, s.vmRefSpan = refNumber(refs.VMs[0])-rng.Start, rng.End-rng.Start
			return
		}
	}
}

// forgetBuildTasks takes out of the registry the Task object vcsim made for
// every creation call of the build (CreateVM, AddHost and the like), and
// with it the reference to it in the task manager's recentTask and in its
// entity's. Nobody has signed in yet, so every task there is is the
// build's. A real vCenter lists a task as recent for ten minutes; these
// stand for work done long before, and at scale they were a tenth of the
// heap. The task manager's history forgets them too: an entry of it names
// its Task object, and one that names a removed object answers a tool that
// follows it with ManagedObjectNotFound.
func (s *Simulator) forgetBuildTasks(ctx *simulator.Context) {
	reg := ctx.Map
	apart := &simulator.Context{}
	listed := map[types.ManagedObjectReference]bool{}
	for _, o := range reg.AllReference("Task") {
		t, ok := o.(*simulator.Task)
		if !ok {
			continue
		}
		// the build waited for each of its tasks; one it did not wait for
		// finishes on its own goroutine, and is not removed half done
		for done := false; !done; {
			reg.WithLock(apart, t, func() {
				done = t.Info.State == types.TaskInfoStateSuccess || t.Info.State == types.TaskInfoStateError
				if done && t.Info.Entity != nil {
					listed[*t.Info.Entity] = true
				}
			})
			if !done {
				time.Sleep(50 * time.Microsecond)
			}
		}
		reg.Remove(ctx, t.Self)
	}
	for ref := range listed {
		if e, ok := reg.Get(ref).(mo.Entity); ok {
			reg.WithLock(apart, e, func() { e.Entity().RecentTask = nil })
		}
	}
	if tm, ok := reg.Get(*s.model.ServiceContent.TaskManager).(*simulator.TaskManager); ok {
		reg.WithLock(apart, tm, func() { tm.RecentTask = nil })
		tm.ForgetHistory()
	}
}

// liveCounter reads vcsim's counter without moving it: the last reference
// handed out. Safe while other requests run.
func liveCounter(ctx *simulator.Context) (int64, error) {
	if err := counterLayout(ctx); err != nil {
		return 0, err
	}
	return atomic.LoadInt64((*int64)(unsafe.Pointer(ctx.Map))), nil
}

// Counter is the last reference number the running vCenter handed out.
func (s *Simulator) Counter() int64 {
	n, _ := liveCounter(s.model.Service.Context)
	return n
}

func counterLayout(ctx *simulator.Context) error {
	field, ok := reflect.TypeOf(ctx.Map).Elem().FieldByName("counter")
	if !ok || field.Type.Kind() != reflect.Int64 || field.Offset != 0 {
		return fmt.Errorf("sim: unsupported vcsim registry counter layout")
	}
	return nil
}

// counter probes the next generated reference and restores the counter. The
// probe is removed before the counter is restored.
func counter(ctx *simulator.Context) (int64, error) {
	probe := &mo.ManagedEntity{}
	ctx.Map.Put(probe)
	n, err := strconv.ParseInt(strings.TrimPrefix(probe.Self.Value, "managedentity-"), 10, 64)
	ctx.Map.Remove(ctx, probe.Self)
	if err != nil {
		return 0, fmt.Errorf("sim: counter probe: %w", err)
	}
	if err := setCounter(ctx, n-1); err != nil {
		return 0, err
	}
	return n - 1, nil
}

// vcsim does not expose its allocation counter. AlignCounter cannot restore
// it because the static model contains fixed references above that counter.
// Validate the upstream layout before accessing the counter, and only do this
// during the single-threaded inventory build after each task has completed.
func setCounter(ctx *simulator.Context, n int64) error {
	if err := counterLayout(ctx); err != nil {
		return err
	}
	atomic.StoreInt64((*int64)(unsafe.Pointer(ctx.Map)), n)
	return nil
}

func (s *Simulator) createDatacenter(ctx *simulator.Context, dc *topology.Datacenter) error {
	root := ctx.Map.Get(s.model.ServiceContent.RootFolder).(*simulator.Folder)
	body := root.CreateDatacenter(ctx, &types.CreateDatacenter{This: root.Self, Name: dc.Name})
	if f := body.Fault(); f != nil {
		return fmt.Errorf("sim: datacenter %s: %s", dc.Name, f.String)
	}
	ref := body.(*methods.CreateDatacenterBody).Res.Returnval
	d := ctx.Map.Get(ref).(*simulator.Datacenter)
	refs := &dcRefs{
		ref:        ref,
		dc:         d,
		hostFolder: ctx.Map.Get(d.HostFolder).(*simulator.Folder),
		vmFolder:   ctx.Map.Get(d.VmFolder).(*simulator.Folder),
		dsFolder:   ctx.Map.Get(d.DatastoreFolder).(*simulator.Folder),
		netFolder:  ctx.Map.Get(d.NetworkFolder).(*simulator.Folder),
		pgs:        map[string]*simulator.DistributedVirtualPortgroup{},
	}
	// one vDS per datacenter, with the portgroups every host attaches to
	spec := types.DVSCreateSpec{ConfigSpec: &types.VMwareDVSConfigSpec{}}
	spec.ConfigSpec.GetDVSConfigSpec().Name = dc.VDS
	tb := refs.netFolder.CreateDVSTask(ctx, &types.CreateDVS_Task{This: refs.netFolder.Self, Spec: spec})
	res, err := s.tasks.result(ctx, tb, taskOf(tb))
	if err != nil {
		return fmt.Errorf("sim: vds %s: %w", dc.VDS, err)
	}
	dvs := ctx.Map.Get(res.(types.ManagedObjectReference)).(*simulator.DistributedVirtualSwitch)
	// vcsim's CreateDVS adds the uplink portgroup through a nested task it
	// does not wait for; wait for it here so the uplink portgroup takes the
	// next MoRef every time instead of racing the objects created after it
	for i := 0; ; i++ {
		var n int
		ctx.Map.WithLock(&simulator.Context{}, dvs, func() { n = len(dvs.Portgroup) })
		if n > 0 {
			break
		}
		if i > 50000 {
			return fmt.Errorf("sim: vds %s: uplink portgroup never appeared", dc.VDS)
		}
		time.Sleep(20 * time.Microsecond)
	}
	dvs.Uuid = dc.VDSUUID
	dvs.Summary.Uuid = dc.VDSUUID
	if cfg, ok := dvs.Config.(*types.VMwareDVSConfigInfo); ok {
		cfg.Uuid = dc.VDSUUID
		shapeSwitchConfig(cfg, dc)
	}
	var pgSpecs []types.DVPortgroupConfigSpec
	for _, pg := range topology.Portgroups {
		pgSpecs = append(pgSpecs, types.DVPortgroupConfigSpec{
			Name: pg, Type: string(types.DistributedVirtualPortgroupPortgroupTypeEarlyBinding), NumPorts: 128,
		})
	}
	tb = dvs.AddDVPortgroupTask(ctx, &types.AddDVPortgroup_Task{This: dvs.Self, Spec: pgSpecs})
	if _, err := s.tasks.result(ctx, tb, taskOf(tb)); err != nil {
		return fmt.Errorf("sim: portgroups: %w", err)
	}
	refs.dvs = dvs
	for _, ref := range dvs.Portgroup {
		pg := ctx.Map.Get(ref).(*simulator.DistributedVirtualPortgroup)
		refs.pgs[pg.Name] = pg
	}
	for _, name := range topology.Portgroups {
		if refs.pgs[name] == nil {
			return fmt.Errorf("sim: portgroup %s not created", name)
		}
	}
	s.dcs[dc] = refs
	return nil
}

// The vDS is served as vcsim's base managed object type,
// DistributedVirtualSwitch, not VmwareDistributedVirtualSwitch as a real
// vCenter reports it: vcsim applies property updates to the switch by the
// field layout of the registered type, so re-registering the object under
// the VMware type breaks every later update to it. Container views by the
// base type (govc find -type DistributedVirtualSwitch) see it; a client
// asking for the VMware type by name does not. A known gap.

// taskOf extracts the task reference from a *_Task method body.
func taskOf(body soap.HasFault) types.ManagedObjectReference {
	switch b := body.(type) {
	case *methods.CreateDVS_TaskBody:
		if b.Res != nil {
			return b.Res.Returnval
		}
	case *methods.AddDVPortgroup_TaskBody:
		if b.Res != nil {
			return b.Res.Returnval
		}
	case *methods.ReconfigureDvs_TaskBody:
		if b.Res != nil {
			return b.Res.Returnval
		}
	case *methods.AddHost_TaskBody:
		if b.Res != nil {
			return b.Res.Returnval
		}
	case *methods.CreateVM_TaskBody:
		if b.Res != nil {
			return b.Res.Returnval
		}
	}
	return types.ManagedObjectReference{}
}

// taskOfDestroy is taskOf for a Destroy_Task body.
func taskOfDestroy(body soap.HasFault) types.ManagedObjectReference {
	if b, ok := body.(*methods.Destroy_TaskBody); ok && b.Res != nil {
		return b.Res.Returnval
	}
	return types.ManagedObjectReference{}
}

func (s *Simulator) createCluster(ctx *simulator.Context, refs *ClusterRefs) error {
	cl := refs.Cluster
	dc := s.dcs[cl.Datacenter]
	body := dc.hostFolder.CreateClusterEx(ctx, &types.CreateClusterEx{This: dc.hostFolder.Self, Name: cl.Name, Spec: types.ClusterConfigSpecEx{}})
	if f := body.Fault(); f != nil {
		return fmt.Errorf("sim: cluster %s: %s", cl.Key, f.String)
	}
	refs.Ref = body.(*methods.CreateClusterExBody).Res.Returnval
	obj := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	cfg := obj.ConfigurationEx.(*types.ClusterConfigInfoEx)
	// vSAN stays disabled in vcsim's eyes while hosts are added so vcsim
	// does not create and share its own "vsanDatastore"; the cluster's own
	// datastore is created here and mounted on each host, and the enabled
	// flag is set in finishCluster.
	cfg.VsanConfigInfo = &types.VsanClusterConfigInfo{
		Enabled:        types.NewBool(false),
		DefaultConfig:  &types.VsanClusterConfigInfoHostDefaultInfo{Uuid: cl.VsanUUID, AutoClaimStorage: types.NewBool(false)},
		VsanEsaEnabled: types.NewBool(cl.Spec.Architecture != "osa"),
	}
	shapeClusterConfig(cfg, cl)
	shapePoolReferences(ctx, obj)
	obj.Configuration.DasConfig = cfg.DasConfig
	obj.Configuration.DrsConfig = cfg.DrsConfig
	s.Env.RegisterCluster(refs.Ref, cl)

	ds, err := s.createDatastore(ctx, dc, cl.Datastore, vsanDatastoreInfo(cl), string(types.HostFileSystemVolumeFileSystemTypeVsan))
	if err != nil {
		return err
	}
	ds.Capability = vsanDatastoreCapability
	refs.Datastore = ds.Self
	ctx.Map.AddReference(ctx, obj, &obj.Datastore, ds.Self)
	return nil
}

// createDatastore makes a datastore entity in the datacenter's datastore
// folder with a backing directory for vcsim's file operations.
func (s *Simulator) createDatastore(ctx *simulator.Context, dc *dcRefs, name string, info types.BaseDatastoreInfo, kind string) (*simulator.Datastore, error) {
	dir := filepath.Join(s.home, strings.NewReplacer("/", "_", " ", "_", "(", "", ")", "").Replace(dc.ref.Value+"-"+name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ds := &simulator.Datastore{}
	ds.Name = name
	base := info.GetDatastoreInfo()
	base.Name = name
	base.Url = dir
	ds.Info = info
	ds.Summary.Type = kind
	ds.Summary.Name = name
	ds.Summary.Url = dir
	ds.Summary.MaintenanceMode = string(types.DatastoreSummaryMaintenanceModeStateNormal)
	ds.Summary.Accessible = true
	ds.Summary.MultipleHostAccess = types.NewBool(kind == string(types.HostFileSystemVolumeFileSystemTypeVsan))
	folder := dc.dsFolder
	ctx.Map.PutEntity(folder, ds)
	ds.Summary.Datastore = &ds.Self
	ds.Browser = putBrowser(ctx, ds.Self, []types.ManagedObjectReference{ds.Self})
	ctx.Map.AppendReference(ctx, folder, &folder.ChildEntity, ds.Self)
	// the datacenter's datastore list, which vcsim's VM creation resolves
	// "[name] path" against
	ctx.Map.AddReference(ctx, dc.dc, &dc.dc.Datastore, ds.Self)
	return ds, nil
}

// mount attaches a datastore to a host the way vcsim's HostDatastoreSystem
// does, with the mount path a real host reports.
func mount(ctx *simulator.Context, hs *simulator.HostSystem, ds *simulator.Datastore, path string) {
	ds.Host = append(ds.Host, types.DatastoreHostMount{
		Key: hs.Self,
		MountInfo: types.HostMountInfo{
			Path:       path,
			AccessMode: string(types.HostMountModeReadWrite),
			Mounted:    types.NewBool(true),
			Accessible: types.NewBool(true),
		},
	})
	dss := ctx.Map.Get(*hs.ConfigManager.DatastoreSystem).(*simulator.HostDatastoreSystem)
	dss.Datastore = append(dss.Datastore, ds.Self)
	hs.Datastore = dss.Datastore
	if b, ok := ctx.Map.Get(hs.DatastoreBrowser).(*simulator.HostDatastoreBrowser); ok {
		b.Datastore = dss.Datastore
	}
}

func (s *Simulator) createHost(ctx *simulator.Context, refs *ClusterRefs, h *topology.Host) error {
	cl := refs.Cluster
	dc := s.dcs[cl.Datacenter]
	ccr := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	tb := ccr.AddHostTask(ctx, &types.AddHost_Task{This: refs.Ref, Spec: types.HostConnectSpec{HostName: h.Name}, AsConnected: true})
	res, err := s.tasks.result(ctx, tb, taskOf(tb))
	if err != nil {
		return fmt.Errorf("sim: host %s: %w", h.Name, err)
	}
	ref := res.(types.ManagedObjectReference)
	hs := ctx.Map.Get(ref).(*simulator.HostSystem)
	hs.Name = h.Name
	hs.Summary.Config.Name = h.Name
	shapeHostReferences(ctx, hs)
	shapeHostOptionDefs(hs)
	hs.Summary.Hardware.Uuid = h.HardwareUUID
	hs.Hardware.SystemInfo.Uuid = h.HardwareUUID
	shapeHost(hs, cl, h, s.Catalog)

	// vDS membership, through the real reconfigure path so the vDS and its
	// portgroups list the host
	tb = dc.dvs.ReconfigureDvsTask(ctx, &types.ReconfigureDvs_Task{This: dc.dvs.Self, Spec: &types.DVSConfigSpec{
		Host: []types.DistributedVirtualSwitchHostMemberConfigSpec{{Operation: string(types.ConfigSpecOperationAdd), Host: ref}},
	}})
	if _, err := s.tasks.result(ctx, tb, taskOf(tb)); err != nil {
		return fmt.Errorf("sim: host %s vds: %w", h.Name, err)
	}
	shapeNetwork(hs, dc.dvs, dc.pgs, h)

	sd := storageDevice(h)
	hs.Config.StorageDevice = sd
	if ss, ok := ctx.Map.Get(*hs.ConfigManager.StorageSystem).(*simulator.HostStorageSystem); ok {
		ss.StorageDeviceInfo = sd
	}

	vs := newHostVsanSystem(ref, cl, h)
	ctx.Map.Put(vs)
	vref := vs.Self
	hs.ConfigManager.VsanSystem = &vref

	// datastores: vcsim mounted its default local datastore on the host
	// (named after the host); replace it with the cluster's vSAN datastore
	// and one local VMFS datastore per unclaimed device
	dss := ctx.Map.Get(*hs.ConfigManager.DatastoreSystem).(*simulator.HostDatastoreSystem)
	for _, old := range dss.Datastore {
		if ds, ok := ctx.Map.Get(old).(*simulator.Datastore); ok {
			removeDatastore(ctx, dc, hs, ds)
		}
	}
	dss.Datastore = nil
	hs.Datastore = nil
	vsan := ctx.Map.Get(refs.Datastore).(*simulator.Datastore)
	mount(ctx, hs, vsan, "/vmfs/volumes/vsan:"+cl.ContainerID)
	hs.Config.FileSystemVolume = &types.HostFileSystemVolumeInfo{
		VolumeTypeList: []string{"VMFS", "NFS", "NFS41", "vsan", "VVOL", "VFFS", "OTHER", "PMEM"},
		MountInfo:      []types.HostFileSystemMountInfo{vsanMount(cl)},
	}

	if err := installHostManagers(ctx, hs); err != nil {
		return err
	}
	s.hosts[h] = hs
	refs.Hosts = append(refs.Hosts, ref)
	s.Env.RegisterHost(ref, cl, h)
	return nil
}

// createLocalDatastore makes the local VMFS datastore of one unclaimed
// device and mounts it on the device's host. It is its own inventory step so
// a device added later takes MoRefs from fresh space instead of growing the
// host's reserved range.
func (s *Simulator) createLocalDatastore(ctx *simulator.Context, refs *ClusterRefs, h *topology.Host, d *topology.Device) error {
	cl := refs.Cluster
	dc := s.dcs[cl.Datacenter]
	hs := s.hosts[h]
	ccr := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	name := fmt.Sprintf("local-%s-%s", cl.StoreName, strings.SplitN(h.Name, ".", 2)[0])
	if d.Index > 0 {
		name = fmt.Sprintf("%s-%d", name, d.Index)
	}
	ds, err := s.createDatastore(ctx, dc, name, vmfsDatastoreInfo(name, d), string(types.HostFileSystemVolumeFileSystemTypeVMFS))
	if err != nil {
		return err
	}
	ds.Capability = vmfsDatastoreCapability
	ds.IormConfiguration = iorm
	shapeVMFSDatastoreSummary(ds, d)
	mount(ctx, hs, ds, "/vmfs/volumes/"+d.VMFSUUID)
	ctx.Map.AddReference(ctx, ccr, &ccr.Datastore, ds.Self)
	fsv := hs.Config.FileSystemVolume
	fsv.MountInfo = append(fsv.MountInfo, vmfsMount(name, d))
	return nil
}

// removeDatastore detaches and deletes a datastore vcsim created for a host.
func removeDatastore(ctx *simulator.Context, dc *dcRefs, hs *simulator.HostSystem, ds *simulator.Datastore) {
	var hosts []types.DatastoreHostMount
	for _, m := range ds.Host {
		if m.Key != hs.Self {
			hosts = append(hosts, m)
		}
	}
	ds.Host = hosts
	if len(hosts) == 0 {
		ctx.Map.RemoveReference(ctx, dc.dsFolder, &dc.dsFolder.ChildEntity, ds.Self)
		ctx.Map.RemoveReference(ctx, dc.dc, &dc.dc.Datastore, ds.Self)
		if parent := hs.Parent; parent != nil {
			if cr, ok := ctx.Map.Get(*parent).(*simulator.ClusterComputeResource); ok {
				ctx.Map.RemoveReference(ctx, cr, &cr.Datastore, ds.Self)
			}
		}
		ctx.Map.Remove(ctx, ds.Self)
		if ds.Browser.Value != "" {
			ctx.Map.Remove(ctx, ds.Browser)
		}
	}
}

func (s *Simulator) createVM(ctx *simulator.Context, refs *ClusterRefs, vm *topology.VM) error {
	cl := refs.Cluster
	dc := s.dcs[cl.Datacenter]
	ccr := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	pool := *ccr.ResourcePool
	if len(refs.Hosts) == 0 {
		return fmt.Errorf("sim: create %s: cluster %s has no host yet", vm.Name, cl.Key)
	}
	// provisional placement on a host that already exists; the final host
	// is set in finishCluster
	hostRef := refs.Hosts[vm.Host%len(refs.Hosts)]
	config := types.VirtualMachineConfigSpec{
		Name:    vm.Name,
		GuestId: string(types.VirtualMachineGuestOsIdentifierOtherGuest),
		// The .vmx keeps the VM's name within its datacenter, as its disk
		// files do and as a real vCenter leaves a renamed VM's files alone.
		// vcsim draws the VM's MAC addresses from this path, so they stay
		// the same too when the VM comes to be named for its datacenter.
		Files: &types.VirtualMachineFileInfo{
			VmPathName: fmt.Sprintf("[%s] %s/%s.vmx", cl.Datastore, vm.NamespaceUUID, vm.Short),
		},
		NumCPUs:  int32(vm.CPUs),
		MemoryMB: int64(vm.MemoryMB),
		Version:  "vmx-21",
	}
	var devices object.VirtualDeviceList
	scsi, err := devices.CreateSCSIController("pvscsi")
	if err != nil {
		return err
	}
	devices = append(devices, scsi)
	if devices, err = attachDisks(devices, scsi.(types.BaseVirtualController), refs.Datastore, cl.Datastore, vm.Disks); err != nil {
		return fmt.Errorf("sim: create %s: %w", vm.Name, err)
	}
	pg := dc.pgs["pg-vm"]
	backing := &types.VirtualEthernetCardDistributedVirtualPortBackingInfo{
		Port: types.DistributedVirtualSwitchPortConnection{SwitchUuid: dc.dvs.Uuid, PortgroupKey: pg.Key},
	}
	nic, err := devices.CreateEthernetCard("vmxnet3", backing)
	if err != nil {
		return err
	}
	devices = append(devices, nic)
	config.DeviceChange, err = devices.ConfigSpec(types.VirtualDeviceConfigSpecOperationAdd)
	if err != nil {
		return err
	}
	tb := dc.vmFolder.CreateVMTask(ctx, &types.CreateVM_Task{This: dc.vmFolder.Self, Config: config, Pool: pool, Host: &hostRef})
	res, err := s.tasks.result(ctx, tb, taskOf(tb))
	if err != nil {
		return fmt.Errorf("sim: create %s: %w", vm.Name, err)
	}
	ref := res.(types.ManagedObjectReference)
	obj := ctx.Map.Get(ref).(*simulator.VirtualMachine)
	// under the VM's lock: Activity makes VMs while tools are reading
	ctx.WithLock(obj, func() {
		obj.Config.Uuid = vm.UUID
		obj.Config.InstanceUuid = vm.InstanceUUID
		obj.Summary.Config.Uuid = vm.UUID
		obj.Summary.Config.InstanceUuid = vm.InstanceUUID
		shapeVM(obj, cl, vm, s.Env.Now)
		if vm.Role == scenario.RolePoweredOff {
			shapeOff(obj)
		}
		// vcsim stamps a VM with the moment it made it, which made every VM
		// look newly provisioned after each start; capacity tools skip new
		// VMs when they look for idle ones
		obj.Config.CreateDate = types.NewTime(vm.Created)
	})
	role := vm.Role
	if role == "" && vm.RightSized {
		role = roleRightSized
	}
	recordVM(ctx, ref, vm, role)
	refs.VMs = append(refs.VMs, ref)
	return nil
}

// finishCluster turns vSAN on once the hosts and VMs exist, fills the
// per-host vSAN config list and the cluster summary, and gives the
// datastore summary its vSAN-shaped URL. Info.Url stays the backing
// directory because vcsim's file operations use it.
func (s *Simulator) finishCluster(ctx *simulator.Context, refs *ClusterRefs) {
	cl := refs.Cluster
	obj := ctx.Map.Get(refs.Ref).(*simulator.ClusterComputeResource)
	cfg := obj.ConfigurationEx.(*types.ClusterConfigInfoEx)
	cfg.VsanConfigInfo.Enabled = types.NewBool(true)
	cfg.VsanHostConfig = nil
	for i, ref := range refs.Hosts {
		h := cl.Hosts[i]
		hs := ctx.Map.Get(ref).(*simulator.HostSystem)
		cfg.VsanHostConfig = append(cfg.VsanHostConfig, vsanHostConfig(ref, cl, h))
		// the host's own: a copy of the cluster's entry would share what it points to
		hc := vsanHostConfig(ref, cl, h)
		hs.Config.VsanHostConfig = &hc
		shapeHostProduct(hs, h)
		shapeHostRuntime(hs, cl, h, s.Env.Now)
	}
	for i, vref := range refs.VMs {
		relocateVM(ctx, vref, refs.Hosts[cl.VMs[i].Host])
	}
	shapeClusterSummary(obj, cl, refs)
	ds := ctx.Map.Get(refs.Datastore).(*simulator.Datastore)
	ds.Summary.Url = fmt.Sprintf("ds:///vmfs/volumes/vsan:%s/", cl.ContainerID)
	shapeDatastoreSummary(ds, cl)
}

// relocateVM moves a VM to its final host: runtime.host and the two hosts'
// vm lists. Creation order, and so the VM's MoRef, is unaffected.
func relocateVM(ctx *simulator.Context, vref, hostRef types.ManagedObjectReference) {
	vm := ctx.Map.Get(vref).(*simulator.VirtualMachine)
	if vm.Runtime.Host != nil && *vm.Runtime.Host == hostRef {
		return
	}
	if vm.Runtime.Host != nil {
		if old, ok := ctx.Map.Get(*vm.Runtime.Host).(*simulator.HostSystem); ok {
			ctx.Map.RemoveReference(ctx, old, &old.Vm, vref)
		}
	}
	host := ctx.Map.Get(hostRef).(*simulator.HostSystem)
	ctx.WithLock(host, func() {
		ctx.Map.Update(ctx, host, []types.PropertyChange{{Name: "vm", Val: inRefOrder(without(host.Vm, vref), vref)}})
	})
	ref := hostRef
	vm.Runtime.Host = &ref
	vm.Summary.Runtime.Host = &ref
}

// inRefOrder is list with ref added in the order of reference numbers: a
// host lists its VMs in the order they were made, however they came to it,
// so a host reads the same whichever way its VMs were placed on it.
func inRefOrder(list []types.ManagedObjectReference, ref types.ManagedObjectReference) []types.ManagedObjectReference {
	n := refNumber(ref)
	i := sort.Search(len(list), func(i int) bool { return refNumber(list[i]) > n })
	out := make([]types.ManagedObjectReference, 0, len(list)+1)
	out = append(append(append(out, list[:i]...), ref), list[i:]...)
	return out
}

// handler serves the service version documents from the capture and
// everything else from vcsim. Before dispatch it applies the scenario's
// /sdk latency and the /vsanHealth latency and timeout holds (outside
// vcsim's per-object lock, so one cluster's hold never stalls another),
// and it answers only the paths serve.APIPath allows. The passwordless
// logins and file methods are refused inside vcsim's dispatch (denyMethod).
type handler struct {
	mux      *http.ServeMux
	cat      *catalog.Catalog
	env      *vsanhealth.Env
	accessMu sync.RWMutex
	timeout  atomic.Int64
	role     func(string) string
	registry *simulator.Registry
	rest     restSessions
	license  licenseSessions
	// signedIn holds the keys of sessions an /sdk answer set as the login
	// cookie: Login, LoginByToken and CloneSession. A clone ticket is never
	// one of them, though govmomi keeps it in the same session list. The
	// value is when a request last presented the session and was let in, on
	// /sdk or a storage service; zero if never. A decision that the session
	// is idle reads it under signedMu, so use and expiry cannot cross. timedOut
	// holds the keys of sessions that were ended for being idle, so that a
	// refusal can still say so; pruneSignedIn bounds both.
	signedMu sync.Mutex
	// capMu makes a sign-in's count of its user's sessions and the evictions
	// that follow one step.
	capMu    sync.Mutex
	signedIn map[string]time.Time
	timedOut map[string]struct{}
	// reapKick restarts reapLoop's wait after a timeout change; reaped is
	// closed when the loop has ended.
	reapKick chan struct{}
	reaped   chan struct{}
	// sweepListed, in tests, runs when a sweep has listed the sessions and
	// has not yet decided on any.
	sweepListed func()
	tls         *serve.Certificate

	sim       *Simulator
	issuer    *signon.Issuer
	trust     *TrustSource
	licensing atomic.Pointer[scenario.Licensing]

	// managerMu guards manager, the "license managed by" marker as last
	// set or reported, and orders the reports of its changes.
	managerMu      sync.Mutex
	manager        *scenario.LicenseManager
	managerChanged func()
}

// UpdateCredentials serializes a policy change with requests and revokes
// affected SOAP and REST sessions without rebuilding the simulator.
func (s *Simulator) UpdateCredentials(update func() ([]string, error)) error {
	h := s.Handler.(*handler)
	h.accessMu.Lock()
	defer h.accessMu.Unlock()
	changed, err := update()
	if err != nil {
		return err
	}
	affected := map[string]bool{}
	for _, name := range changed {
		affected[name] = true
	}
	reg := s.model.Service.Context.Map
	probe := &simulator.Session{Map: reg, Registry: simulator.NewRegistry()}
	sm := reg.SessionManager()
	view := probe.Get(sm.Reference()).(*simulator.SessionManager)
	var ids []string
	for _, session := range view.SessionList {
		if affected["*"] || affected[session.UserName] {
			ids = append(ids, session.Key)
		}
	}
	if len(ids) > 0 {
		sm.TerminateSession(&simulator.Context{Session: &simulator.Session{}, Map: reg}, &types.TerminateSession{SessionId: ids})
	}
	h.rest.mu.Lock()
	for token, session := range h.rest.tokens {
		if affected["*"] || affected[session.user] {
			delete(h.rest.tokens, token)
		}
	}
	for id, bearer := range h.rest.issued {
		if affected["*"] || affected[bearer.user] {
			delete(h.rest.issued, id)
		}
	}
	for id, query := range h.rest.stats {
		if affected["*"] || affected[query.user] {
			close(query.done)
			delete(h.rest.stats, id)
		}
	}
	h.rest.mu.Unlock()
	h.license.revoke(func(user string) bool { return affected["*"] || affected[user] })
	return nil
}

// SessionUser names the account a request is signed in as: the user of its
// SOAP session cookie, or of its REST session token. It is empty for a
// request that carries neither, or whose session has ended.
func (s *Simulator) SessionUser(r *http.Request) string {
	h := s.Handler.(*handler)
	if token := r.Header.Get("vmware-api-session-id"); token != "" {
		h.rest.mu.Lock()
		session, ok := h.rest.tokens[token]
		h.rest.mu.Unlock()
		if ok {
			return session.user
		}
	}
	cookie, err := r.Cookie(soap.SessionCookieName)
	if err != nil {
		return ""
	}
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	view := probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager)
	for _, session := range view.SessionList {
		if session.Key == cookie.Value {
			return session.UserName
		}
	}
	return ""
}

// SetSessionTimeout changes the idle timeout for both existing and new sessions.
func (s *Simulator) SetSessionTimeout(timeout time.Duration) {
	h := s.Handler.(*handler)
	h.timeout.Store(int64(timeout))
	select {
	case h.reapKick <- struct{}{}:
	default:
	}
}

func (h *handler) expireSOAPSession(r *http.Request) {
	timeout := time.Duration(h.timeout.Load())
	if timeout <= 0 {
		return
	}
	cookie, err := r.Cookie(soap.SessionCookieName)
	if err != nil {
		return
	}
	for _, session := range h.soapSessions() {
		if session.Key == cookie.Value {
			if h.idle(session, timeout, true) {
				h.endSOAPSession(session, true)
			}
			return
		}
	}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// the listener's Guard answers these first; this keeps any other route
	// to the handler from reaching vcsim's mux with a path it does not serve
	if !serve.APIPath(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	// a call to /sdk or /vsanHealth takes the gate after the delay the
	// scenario puts on it, so that an edit never waits out a delay
	soapCall := r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/sdk") || strings.HasPrefix(r.URL.Path, "/vsanHealth"))
	if !soapCall && !ungated(r) {
		h.sim.gate.RLock()
		defer h.sim.gate.RUnlock()
	}
	// Serialize session creation with credential changes, without making a
	// slow inventory or performance query delay an administrative update.
	if (r.URL.Path == "/api/session" || r.URL.Path == legacySessionPath) && r.Method == http.MethodPost {
		h.accessMu.RLock()
		defer h.accessMu.RUnlock()
	}
	h.expireSOAPSession(r)
	if h.caRoot(w, r) {
		return
	}
	if h.rest.serve(w, r) {
		return
	}
	if h.serveLicense(w, r) {
		return
	}
	if h.serveLookup(w, r) || h.serveSSOAdmin(w, r) || h.serveSTS(w, r) || h.servePbm(w, r) || h.serveSms(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><html><head><title>VMware vSphere</title></head><body><h1>VMware vSphere</h1><p>vCenter API Simulator</p></body></html>`)
			return
		case "/sdk", "/sdk/":
			http.NotFound(w, r)
			return
		case "/vsanHealth", "/vsanHealth/":
			w.WriteHeader(http.StatusNotImplemented)
			return
		case "/sdk/vimService.wsdl":
			w.Header().Set("Content-Type", "text/xml; charset=UTF-8")
			_, _ = fmt.Fprint(w, vimServiceWSDL)
			return
		}
	}
	switch r.URL.Path {
	case "/sdk/vimServiceVersions.xml":
		w.Header().Set("Content-Type", "text/xml; charset=UTF-8")
		fmt.Fprint(w, h.cat.VimServiceVersions)
	case "/sdk/vsanServiceVersions.xml", "/vsanHealth/vsanServiceVersions.xml":
		w.Header().Set("Content-Type", "text/xml; charset=UTF-8")
		fmt.Fprint(w, h.cat.VsanServiceVersions)
	default:
		next := http.Handler(h.mux)
		// a wait: not gated, and not a write (decided once, after the body
		// is read: it decodes a body that can be large)
		free := false
		if r.Method == http.MethodPost && (strings.HasPrefix(r.URL.Path, "/sdk") || strings.HasPrefix(r.URL.Path, "/vsanHealth")) {
			body, err := serve.Body(r)
			if err != nil {
				serve.BodyError(w, err)
				return
			}
			free = ungated(r)
			if strings.HasPrefix(r.URL.Path, "/sdk") && bytes.Contains(body, []byte("SessionManager")) {
				h.accessMu.RLock()
				defer h.accessMu.RUnlock()
			}
			if h.readOnlyRequest(r, body) {
				noPermission(w)
				return
			}
			if h.datastoreFetch(w, r, body) {
				return
			}
			if h.currentSessionNull(w, r, body) {
				return
			}
			switch {
			case strings.HasPrefix(r.URL.Path, "/sdk"):
				defer h.noteLogins(w)
				if !free {
					if op := writeOperation(body); !keptWrite(op, body) {
						// a change a rebuild does not keep: what is edited in
						// place from now on would keep it, so it is rebuilt
						// instead (see Simulator.checkEdit)
						written := &writeStatus{ResponseWriter: w}
						w = written
						defer func() {
							if written.ok() {
								h.sim.noteToolWrite(op)
							}
						}()
					}
				}
				if bytes.Contains(body, []byte("LoginBySessionTicket")) && soapOperation(body) == "LoginBySessionTicket" {
					invalidTicket(w)
					return
				}
				if bytes.Contains(body, []byte("Fetch")) && soapOperation(body) == "Fetch" {
					cookie, err := r.Cookie(soap.SessionCookieName)
					shape := &fetchShape{ResponseWriter: w, typ: decodeSOAPRequest(body).targetType, prop: fetchProperty(body), signed: err == nil && h.liveSession(cookie.Value)}
					original := body
					shape.summary = func() (int, []byte) {
						inner := r.Clone(r.Context())
						request := summaryExFetch(original)
						inner.Body, inner.ContentLength = io.NopCloser(bytes.NewReader(request)), int64(len(request))
						read := &fetchShape{ResponseWriter: w}
						// after the request let go of the gate: this read
						// takes it again
						h.sim.gate.RLock()
						h.mux.ServeHTTP(read, inner)
						h.sim.gate.RUnlock()
						if read.status == 0 {
							read.status = http.StatusOK
						}
						return read.status, read.body.Bytes()
					}
					defer shape.finish()
					w = shape
				}
				if bytes.Contains(body, []byte("Extension")) {
					switch op := soapOperation(body); {
					case extensionWrites[op]:
						// after the answer, whatever it was: report the
						// marker if this request changed it
						defer h.reportLicenseManager()
					case op == "FindExtension":
						plain := &plainDescription{ResponseWriter: w}
						defer plain.finish()
						w = plain
					}
				}
				if d := h.env.Knobs.SDKDelay(); d != nil {
					time.Sleep(d.Duration(rand.Float64()))
				}
				if r.URL.Path == "/sdk" || r.URL.Path == "/sdk/vimService" {
					next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !h.serveVMResize(w, r, body) {
							h.mux.ServeHTTP(w, r)
						}
					})
				}
			default:
				if hold := h.env.Hold(body); hold > 0 {
					time.Sleep(hold)
				}
			}
		}
		if soapCall && !free {
			h.sim.gate.RLock()
			defer h.sim.gate.RUnlock()
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/sdk") && predates90(r) {
			serveBefore90(w, r, next)
			return
		}
		next.ServeHTTP(w, r)
	}
}

// ungated reports a request that an edit made in place does not wait for:
// a wait for updates, which is parked for as long as its client asks and
// reads objects under their own locks, and the JSON-RPC endpoints, whose
// statistics streams stay attached and read nothing an edit changes.
func ungated(r *http.Request) bool {
	switch {
	case r.URL.Path == "/api" || r.URL.Path == "/stats":
		return true
	case r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/sdk"):
		return false
	}
	body, err := serve.Body(r)
	if err != nil || !bytes.Contains(body, []byte("For")) {
		return false
	}
	switch soapOperation(body) {
	case "WaitForUpdatesEx", "WaitForUpdates", "CheckForUpdates":
		return true
	}
	return false
}

// noteLogins records the session cookies an /sdk answer set, and keeps the
// user that signed in within its number of sessions.
func (h *handler) noteLogins(w http.ResponseWriter) {
	res := http.Response{Header: w.Header()}
	for _, c := range res.Cookies() {
		if c.Name == soap.SessionCookieName && c.Value != "" {
			h.signedMu.Lock()
			if h.signedIn == nil {
				h.signedIn = map[string]time.Time{}
			}
			_, known := h.signedIn[c.Value]
			if !known {
				h.signedIn[c.Value] = time.Time{}
			}
			if len(h.signedIn)+len(h.timedOut) > 4096 {
				h.pruneSignedIn()
			}
			h.signedMu.Unlock()
			if !known {
				h.capSOAPSessions(c.Value)
			}
		}
	}
}

// pruneSignedIn forgets keys of sessions that no longer exist. The caller
// holds signedMu.
func (h *handler) pruneSignedIn() {
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	view := probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager)
	live := make(map[string]struct{}, len(view.SessionList))
	for _, s := range view.SessionList {
		live[s.Key] = struct{}{}
	}
	for k := range h.signedIn {
		if _, ok := live[k]; !ok {
			delete(h.signedIn, k)
		}
	}
	clear(h.timedOut)
}

// invalidTicket answers LoginBySessionTicket the way a real vCenter answers a
// ticket it did not issue. The simulator issues no session tickets, so every
// ticket is one it did not issue; a tool that tries a stored session id as a
// ticket falls back to signing in, as it does against a real vCenter.
func invalidTicket(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsd="http://www.w3.org/2001/XMLSchema" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><soapenv:Body><soapenv:Fault><faultcode>ServerFaultCode</faultcode><faultstring>The session ticket is invalid.</faultstring><detail><InvalidTicketFault xmlns="urn:vim25" xsi:type="InvalidTicket"></InvalidTicketFault></detail></soapenv:Fault></soapenv:Body></soapenv:Envelope>`)
}

// A read-only user may query inventory, create and edit the views of its own
// session and log out;
// unrecognized operations are refused until classified as safe.
func (h *handler) readOnlyRequest(r *http.Request, body []byte) bool {
	if h.role == nil {
		return false
	}
	cookie, err := r.Cookie(soap.SessionCookieName)
	if err != nil {
		return false
	}
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	view := probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager)
	user := ""
	for _, session := range view.SessionList {
		if session.Key == cookie.Value {
			user = session.UserName
			break
		}
	}
	if h.role(user) != "read-only" {
		return false
	}
	return !readOperation(soapOperation(body))
}

// readOperation reports an operation that changes nothing in the
// inventory: a read, a session's own, or a collector's or view's.
func readOperation(op string) bool {
	for _, prefix := range []string{"Retrieve", "Query", "Fetch", "Find", "Has", "List", "Search", "Get", "VsanPerfQuery", "VsanPerfGet", "VsanQuery", "VsanGet", "VsanClusterGet", "VsanHealthQuery", "VsanHealthGet", "VsanHealthIs", "VsanVitGet", "VsanVitQuery"} {
		if strings.HasPrefix(op, prefix) {
			return true
		}
	}
	switch op {
	case "DataProviderQuery", "Login", "LoginByToken", "Logout", "CurrentTime", "SessionIsActive", "ContinueRetrievePropertiesEx", "CancelRetrievePropertiesEx", "CreateContainerView", "CreateListView", "ModifyListView", "ResetListView", "DestroyView", "WaitForUpdates", "WaitForUpdatesEx", "CancelWaitForUpdates", "CreateFilter", "CreatePropertyCollector", "DestroyPropertyFilter", "DestroyPropertyCollector", "CreateCollectorForEvents", "CreateCollectorForTasks", "ReadNextEvents", "ReadNextTasks", "ReadPreviousEvents", "ReadPreviousTasks", "DestroyCollector", "ResetCollector", "RewindCollector", "SetCollectorPageSize":
		return true
	}
	return false
}

// soapOperation follows the same Envelope and deferred Body decoding as
// simulator.UnmarshalBody. In particular, comments and header content cannot
// select the operation that the simulator executes. Invalid XML fails closed.
func soapOperation(data []byte) string {
	var body soapBody
	env := soap.Envelope{Header: &soap.Header{Security: new(simulator.Element)}, Body: &body}
	if err := xml.Unmarshal(data, &env); err != nil {
		return ""
	}
	decoder := xml.NewDecoder(strings.NewReader(body.inner))
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if start, ok := token.(xml.StartElement); ok {
			return start.Name.Local
		}
	}
}

type soapBody struct{ inner string }

func (b *soapBody) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var inner struct {
		Content string `xml:",innerxml"`
	}
	if err := d.DecodeElement(&inner, &start); err != nil {
		return err
	}
	b.inner = inner.Content
	return nil
}

func noPermission(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, `<?xml version="1.0"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><soapenv:Fault><faultcode>ServerFaultCode</faultcode><faultstring>Permission denied</faultstring><detail><NoPermissionFault xmlns="urn:vim25"/></detail></soapenv:Fault></soapenv:Body></soapenv:Envelope>`)
}

// attachDisks adds a VM's disks to its SCSI controller. A controller has
// scenario.MaxDisksPerVM free units; past that the device list has none
// left (unit -1), and the next disk would index outside it, so that is an
// error, not a panic.
func attachDisks(devices object.VirtualDeviceList, scsi types.BaseVirtualController, ds types.ManagedObjectReference, store string, disks []*topology.VDisk) (object.VirtualDeviceList, error) {
	for _, d := range disks {
		disk := devices.CreateDisk(scsi, ds, fmt.Sprintf("[%s] %s", store, d.Path))
		if disk.UnitNumber == nil || *disk.UnitNumber < 0 {
			return devices, fmt.Errorf("a VM's SCSI controller takes at most %d disks, and this VM has %d", scenario.MaxDisksPerVM, len(disks))
		}
		disk.CapacityInKB = d.CapacityKB
		devices = append(devices, disk)
	}
	return devices, nil
}

// References lists every object the running vCenter's registry holds, for
// checks that compare one vCenter with another as a client reads them.
func (s *Simulator) References() []types.ManagedObjectReference {
	var out []types.ManagedObjectReference
	for _, o := range s.model.Service.Context.Map.AllReference("") {
		out = append(out, o.Reference())
	}
	return out
}
