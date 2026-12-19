package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// The four edits a running vCenter takes in place (add or remove a cluster,
// add or remove hosts) are checked against the rebuild they replace: the
// vCenter an edit leaves behind must read, to a client, exactly as the one
// the rebuild path builds from the same start, and as the one a restart
// builds from what was saved.

// pair is two four-host clusters with two VMs a host and a local disk each:
// small, and with every kind of object a cluster has.
func pair(t *testing.T) *scenario.Scenario {
	t.Helper()
	s := scenario.Phase1("pair")
	s.Auth.Users = []scenario.User{{Name: "administrator@vsphere.local", Password: "first-password"}}
	s.Datacenters[0].Clusters = 2
	s.Defaults.Hosts = 4
	s.Defaults.VMs.PerHost = scenario.IntPtr(2)
	s.Defaults.Host.LocalDevices = scenario.IntPtr(1)
	s.Vary, s.Clusters = scenario.Vary{}, nil
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

// medium is the ten-cluster example: clusters of different sizes, devices
// and deduplication, with the account the tests sign in with.
func medium(t *testing.T) *scenario.Scenario {
	t.Helper()
	s := tenClusters(t)
	s.Auth.Users = []scenario.User{{Name: "administrator@vsphere.local", Password: "first-password"}}
	return s
}

// edit is one of the four in-place edits, made through the console.
type edit struct {
	name string
	run  func(t *testing.T, c *Controller)
}

var inPlaceEdits = []edit{
	{"add-cluster", func(t *testing.T, c *Controller) {
		must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 4, "vms": 2})
	}},
	{"remove-cluster", func(t *testing.T, c *Controller) {
		if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
			t.Fatal(err)
		}
	}},
	{"add-hosts", func(t *testing.T, c *Controller) {
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 2})
	}},
	{"remove-hosts", func(t *testing.T, c *Controller) {
		must(t, c, "remove-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pick": []string{"esx02"}})
	}},
	// the host added back gets the VM numbers the removed one had (Activity
	// has not started, so they are not kept), and its VMs are made again
	{"remove-then-add-hosts", func(t *testing.T, c *Controller) {
		must(t, c, "remove-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pick": []string{"esx04"}})
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	}},
}

// withRebuild runs f with every change made by a rebuild, as before there
// was an in-place path.
func withRebuild(f func()) {
	was := inPlaceOff
	inPlaceOff = true
	defer func() { inPlaceOff = was }()
	f()
}

func TestInPlaceEditsMatchRebuild(t *testing.T) {
	for _, size := range []struct {
		name string
		sc   func(*testing.T) *scenario.Scenario
	}{{"small", pair}, {"medium", medium}} {
		for _, e := range inPlaceEdits {
			t.Run(size.name+"/"+e.name, func(t *testing.T) {
				if raceEnabled && size.name == "medium" {
					// equivalence is checked at both sizes without -race;
					// with it, the small size covers the edit's concurrency
					// and the medium one would take the package past ten
					// minutes
					t.Skip("medium size runs without -race")
				}
				since := time.Now().Add(-time.Minute)
				clk := &clock{t: monday9}
				dirA, dirB := t.TempDir(), t.TempDir()
				a := newCtlAt(t, size.sc(t), dirA, "h", clk.now)
				b := newCtlAt(t, size.sc(t), dirB, "h", clk.now)
				// a tool is signed in to each, as one would be
				ca, _ := dumpClient(t, a)
				wasA, wasB := a.applied().sim, b.applied().sim
				e.run(t, a)
				withRebuild(func() { e.run(t, b) })
				if a.applied().sim != wasA {
					t.Errorf("%s rebuilt the vCenter; it is to be made in place", e.name)
				}
				if b.applied().sim == wasB {
					t.Fatal("the rebuild path did not rebuild")
				}
				if _, err := methods.GetCurrentTime(context.Background(), ca); err != nil {
					t.Errorf("the tool's session did not survive %s: %v", e.name, err)
				}
				da := dumpVC(t, a, since)
				db := dumpVC(t, b, since)
				compareDumps(t, "in place", da, "rebuilt", db)
				compareSaved(t, dirA, dirB)
				// a restart from what the in-place edit saved builds the same
				a.Close()
				r := newCtlAt(t, size.sc(t), dirA, "h", clk.now)
				compareDumps(t, "in place", da, "restarted", dumpVC(t, r, since))
			})
		}
	}
}

// compareSaved requires the scenario and the registry two controllers saved
// to be the same, byte for byte.
func compareSaved(t *testing.T, dirA, dirB string) {
	t.Helper()
	read := func(dir string) persisted {
		b, err := os.ReadFile(filepath.Join(dir, "console.json"))
		if err != nil {
			t.Fatal(err)
		}
		var p persisted
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := read(dirA), read(dirB)
	if dir := os.Getenv("VCSIM_INPLACE_DUMP"); dir != "" {
		name := strings.ReplaceAll(t.Name(), "/", "_")
		_ = os.WriteFile(filepath.Join(dir, name+"-registry-inplace.json"), a.Registry, 0o644)
		_ = os.WriteFile(filepath.Join(dir, name+"-registry-rebuilt.json"), b.Registry, 0o644)
	}
	if string(a.Scenario) != string(b.Scenario) {
		t.Errorf("saved scenario differs:\n%s", lineDiff(string(a.Scenario), string(b.Scenario)))
	}
	if string(a.Registry) != string(b.Registry) {
		t.Errorf("saved registry differs:\n%s", lineDiff(string(a.Registry), string(b.Registry)))
	}
	if a.Version != b.Version {
		t.Errorf("saved version %d in place, %d rebuilt", a.Version, b.Version)
	}
}

// dumpClient signs a tool in to the controller's vCenter.
func dumpClient(t *testing.T, c *Controller) (*vim25.Client, string) {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	return activityClient(t, srv.URL), srv.URL
}

var (
	// the properties whose value a vCenter takes from the wall clock when
	// it makes or changes something: an extension's heartbeat, an alarm's
	// and a customization's last change, a VM's configuration change, a
	// host certificate's expiry, when a datastore's and a VM's storage
	// figures were read
	dumpStampRE  = regexp.MustCompile(`<(lastHeartbeatTime|lastModifiedTime|lastUpdateTime|modified|notAfter|timestamp)>([^<]*)</(?:lastHeartbeatTime|lastModifiedTime|lastUpdateTime|modified|notAfter|timestamp)>`)
	dumpChangeRE = regexp.MustCompile(`<changeVersion>\d+</changeVersion>`)
	dumpBootRE   = regexp.MustCompile(`<bootTime>([^<]*)</bootTime>`)
	dumpWall     = "WALL-CLOCK"
)

// historyProperties are what records the history of a vCenter rather than
// its inventory: who is signed in, and the latest event. An edit in place
// keeps them, as a real vCenter does, where a rebuild starts them again.
var historyProperties = map[string]bool{
	"SessionManager\x00sessionList":    true,
	"SessionManager\x00currentSession": true,
	"EventManager\x00latestEvent":      true,
}

// dumpVC reads every property of every object of the controller's vCenter
// as a client reads it: RetrievePropertiesEx over /sdk with all set. A few
// named values are replaced by a marker, so that they compare equal where
// both sides have one: the wall-clock stamps above when read after since;
// the directories and addresses that are this run's (behind the
// datastores, vcsim's own, the one the dump reads through); and, when
// builds are given, what a build at one of those moments stamps, which a
// rebuild at a later moment stamps later: a host's or VM's boot time (the
// build's clock less whole hours, as shapeHostRuntime and shapeVM count
// them), the uptime that follows from it, and when a VM's storage figures
// were set. Every other value is kept as it is.
func dumpVC(t *testing.T, c *Controller, since time.Time, builds ...time.Time) map[string]string {
	t.Helper()
	client, url := dumpClient(t, c)
	ctx := context.Background()
	refs := c.applied().sim.References()
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Type != refs[j].Type {
			return refs[i].Type < refs[j].Type
		}
		return refs[i].Value < refs[j].Value
	})
	home := simHome(t, c)
	listen := strings.TrimPrefix(url, "http://")
	// vcsim's own directory and address, which it shows as settings
	setting := func(name string) string {
		opts, err := methods.QueryOptions(ctx, client, &types.QueryOptions{This: *client.ServiceContent.Setting, Name: name})
		if err != nil || len(opts.Returnval) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		v, _ := opts.Returnval[0].GetOptionValue().Value.(string)
		if v == "" {
			t.Fatalf("%s is not set", name)
		}
		return v
	}
	vcsimHome, vcsimURL := setting("vcsim.home"), setting("vcsim.server.url")
	now := c.now()
	built := func(v string) bool {
		at, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return false
		}
		for _, b := range builds {
			d := b.Sub(at)
			if d >= 24*time.Hour && d < 264*time.Hour && d%time.Hour == 0 {
				return true
			}
		}
		return false
	}
	norm := func(s string) string {
		s = dumpStampRE.ReplaceAllStringFunc(s, func(v string) string {
			m := dumpStampRE.FindStringSubmatch(v)
			at, err := time.Parse(time.RFC3339Nano, m[2])
			if err != nil {
				return v
			}
			if at.After(since) {
				return "<" + m[1] + ">" + dumpWall + "</" + m[1] + ">"
			}
			// when a VM's storage figures were set: by a build, at its moment
			if m[1] == "timestamp" && slices.ContainsFunc(builds, at.Equal) {
				return "<timestamp>BUILD-CLOCK</timestamp>"
			}
			return v
		})
		s = dumpChangeRE.ReplaceAllStringFunc(s, func(v string) string {
			if at, err := strconv.ParseInt(v[len("<changeVersion>"):len(v)-len("</changeVersion>")], 10, 64); err == nil && at > since.UnixNano() {
				return "<changeVersion>" + dumpWall + "</changeVersion>"
			}
			return v
		})
		// a host's or VM's uptime is the clock less its boot time: when
		// that boot time is a build's, the uptime follows it
		if m := dumpBootRE.FindStringSubmatch(s); m != nil && built(m[1]) {
			boot, _ := time.Parse(time.RFC3339Nano, m[1])
			up := strconv.FormatInt(int64(now.Sub(boot)/time.Second), 10)
			for _, name := range []string{"uptime", "uptimeSeconds"} {
				s = strings.ReplaceAll(s, "<"+name+">"+up+"</"+name+">", "<"+name+">SINCE-BUILD-CLOCK</"+name+">")
			}
		}
		s = dumpBootRE.ReplaceAllStringFunc(s, func(v string) string {
			if built(dumpBootRE.FindStringSubmatch(v)[1]) {
				return "<bootTime>BUILD-CLOCK</bootTime>"
			}
			return v
		})
		s = strings.ReplaceAll(s, home, "HOME")
		s = strings.ReplaceAll(s, vcsimHome, "VCSIM-HOME")
		s = strings.ReplaceAll(s, vcsimURL, "VCSIM-URL")
		return strings.ReplaceAll(s, listen, "LISTEN")
	}
	out := map[string]string{}
	// the objects /vsanHealth serves, which /sdk does not read
	for _, ref := range c.applied().sim.Env.References() {
		out["vsanHealth "+ref.Type+":"+ref.Value] = "exists"
	}
	for _, ref := range refs {
		switch ref.Type {
		case "DataProviderResourceModel", "VcsimulatorVMRoles", "VcsimulatorLoad", "VcsimulatorTaskWaiter":
			continue
		}
		res, err := methods.RetrievePropertiesEx(ctx, client, &types.RetrievePropertiesEx{
			This: client.ServiceContent.PropertyCollector,
			SpecSet: []types.PropertyFilterSpec{{
				PropSet:   []types.PropertySpec{{Type: ref.Type, All: types.NewBool(true)}},
				ObjectSet: []types.ObjectSpec{{Obj: ref}},
			}},
		})
		if err != nil {
			t.Fatalf("%v: %v", ref, err)
		}
		if res.Returnval == nil || len(res.Returnval.Objects) != 1 {
			t.Fatalf("%v: not one object", ref)
		}
		o := res.Returnval.Objects[0]
		key := ref.Type + ":" + ref.Value
		out[key] = "exists"
		for _, p := range o.PropSet {
			if historyProperties[ref.Type+"\x00"+p.Name] {
				continue
			}
			b, err := xml.Marshal(p)
			if err != nil {
				t.Fatalf("%v %s: %v", ref, p.Name, err)
			}
			out[key+" "+p.Name] = norm(string(b))
		}
		for _, m := range o.MissingSet {
			b, _ := xml.Marshal(m)
			out[key+" (missing) "+m.Path] = norm(string(b))
		}
	}
	return out
}

// simHome is the directory the controller's vCenter keeps its datastores
// in.
func simHome(t *testing.T, c *Controller) string {
	t.Helper()
	ds, ok := c.applied().sim.Get(c.applied().sim.Clusters[0].Datastore).(*simulator.Datastore)
	if !ok {
		t.Fatal("no datastore")
	}
	return filepath.Dir(ds.Info.GetDatastoreInfo().Url)
}

// withoutTaskHistory is a dump without the tasks the vCenter lists, and
// what lists them: a rebuild starts that history again, where a vCenter
// changed in place keeps it, for ten minutes after each task ends.
func withoutTaskHistory(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if strings.HasPrefix(k, "Task:") || strings.HasSuffix(k, " recentTask") {
			continue
		}
		out[k] = v
	}
	return out
}

// compareDumps fails for every property one side has and the other has not
// or has with another value.
func compareDumps(t *testing.T, an string, a map[string]string, bn string, b map[string]string) {
	t.Helper()
	var bad, full []string
	for k, v := range a {
		w, ok := b[k]
		switch {
		case !ok:
			bad = append(bad, fmt.Sprintf("%s: only %s has it", k, an))
			full = append(full, bad[len(bad)-1])
		case v != w:
			bad = append(bad, fmt.Sprintf("%s:\n  %s %s\n  %s %s", k, an, clip(v), bn, clip(w)))
			full = append(full, fmt.Sprintf("%s:\n  %s %s\n  %s %s", k, an, v, bn, w))
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			bad = append(bad, fmt.Sprintf("%s: only %s has it", k, bn))
			full = append(full, bad[len(bad)-1])
		}
	}
	sort.Strings(bad)
	sort.Strings(full)
	if dir := os.Getenv("VCSIM_INPLACE_DUMP"); dir != "" && len(bad) > 0 {
		name := filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "_")+"-"+bn)
		_ = os.WriteFile(name+".txt", []byte(strings.Join(full, "\n")), 0o644)
		for side, m := range map[string]map[string]string{an: a, bn: b} {
			var keys []string
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			_ = os.WriteFile(name+"-keys-"+strings.ReplaceAll(side, " ", "")+".txt", []byte(strings.Join(keys, "\n")), 0o644)
		}
	}
	for i, line := range bad {
		if i == 25 {
			t.Errorf("and %d more differences", len(bad)-25)
			break
		}
		t.Error(line)
	}
}

func clip(s string) string {
	if len(s) > 600 {
		return s[:600] + "…"
	}
	return s
}

// lineDiff lists the lines of two texts that differ, by position, with the
// lines before them for context.
func lineDiff(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	var out []string
	for i := 0; i < max(len(x), len(y)) && len(out) < 40; i++ {
		var l, r string
		if i < len(x) {
			l = x[i]
		}
		if i < len(y) {
			r = y[i]
		}
		if l != r {
			out = append(out, fmt.Sprintf("line %d\n  in place %s\n  rebuilt  %s", i+1, l, r))
		}
	}
	return strings.Join(out, "\n")
}

// A tool signed in before an in-place edit stays signed in, and a wait it
// has open goes on and reports the edit as updates: applied to what the
// tool had, they leave what a fresh read of the vCenter returns.
func TestInPlaceEditsReachWaitingTools(t *testing.T) {
	for _, e := range inPlaceEdits {
		t.Run(e.name, func(t *testing.T) {
			clk := &clock{t: monday9}
			c := newCtlAt(t, pair(t), "", "h", clk.now)
			srv := httptest.NewServer(c)
			defer srv.Close()
			client := activityClient(t, srv.URL)
			ctx := context.Background()
			pc := client.ServiceContent.PropertyCollector
			spec := waitSpec(t, client)
			if _, err := methods.CreateFilter(ctx, client, &types.CreateFilter{This: pc, Spec: spec}); err != nil {
				t.Fatal(err)
			}
			seen := map[types.ManagedObjectReference]map[string]string{}
			first, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(0)}})
			if err != nil || first.Returnval == nil {
				t.Fatalf("first wait: %v", err)
			}
			applyUpdates(t, seen, first.Returnval)
			version := first.Returnval.Version

			// the wait is open while the edit is made
			type result struct {
				res *types.WaitForUpdatesExResponse
				err error
			}
			open := make(chan result, 1)
			go func() {
				res, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(60)}})
				open <- result{res, err}
			}()
			time.Sleep(100 * time.Millisecond)
			was := c.applied().sim
			e.run(t, c)
			if c.applied().sim != was {
				t.Fatalf("%s rebuilt the vCenter", e.name)
			}
			r := <-open
			if r.err != nil {
				t.Fatalf("the open wait failed: %v", r.err)
			}
			if r.res.Returnval == nil {
				t.Fatal("the open wait ended without the edit")
			}
			applyUpdates(t, seen, r.res.Returnval)
			version = r.res.Returnval.Version
			// what is still on its way
			for {
				res, err := methods.WaitForUpdatesEx(ctx, client, &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: types.NewInt32(1)}})
				if err != nil {
					t.Fatal(err)
				}
				if res.Returnval == nil {
					break
				}
				applyUpdates(t, seen, res.Returnval)
				version = res.Returnval.Version
			}
			if _, err := methods.GetCurrentTime(ctx, client); err != nil {
				t.Fatalf("the tool's session did not survive: %v", err)
			}
			now := readSpec(t, client, spec)
			compareSeen(t, seen, now)
		})
	}
}

// waitSpec watches, from each datacenter down, what a monitoring tool
// does: clusters, hosts, VMs, datastores and the switch.
func waitSpec(t *testing.T, client *vim25.Client) types.PropertyFilterSpec {
	t.Helper()
	var root mo.Folder
	if err := property.DefaultCollector(client).RetrieveOne(context.Background(), client.ServiceContent.RootFolder, []string{"childEntity"}, &root); err != nil {
		t.Fatal(err)
	}
	spec := types.PropertyFilterSpec{PropSet: []types.PropertySpec{
		{Type: "Datacenter", PathSet: []string{"name", "datastore", "network"}},
		{Type: "ClusterComputeResource", PathSet: []string{"name", "host", "datastore", "network", "resourcePool", "summary", "configurationEx", "triggeredAlarmState", "overallStatus"}},
		{Type: "HostSystem", PathSet: []string{"name", "parent", "vm", "datastore", "network", "runtime", "summary", "config", "triggeredAlarmState"}},
		{Type: "VirtualMachine", PathSet: []string{"name", "parent", "resourcePool", "datastore", "network", "runtime", "summary", "config", "storage", "layoutEx"}},
		{Type: "Datastore", PathSet: []string{"name", "host", "vm", "summary", "info"}},
		{Type: "ResourcePool", PathSet: []string{"name", "vm", "resourcePool"}},
		{Type: "Folder", PathSet: []string{"name", "childEntity", "triggeredAlarmState"}},
		{Type: "DistributedVirtualSwitch", PathSet: []string{"name", "summary", "config"}},
		{Type: "DistributedVirtualPortgroup", PathSet: []string{"name", "host", "vm"}},
	}}
	for _, o := range root.ChildEntity {
		spec.ObjectSet = append(spec.ObjectSet, types.ObjectSpec{Obj: o, Skip: types.NewBool(false), SelectSet: adapterTraversal()})
	}
	return spec
}

// applyUpdates applies an update set to what a tool holds.
func applyUpdates(t *testing.T, seen map[types.ManagedObjectReference]map[string]string, set *types.UpdateSet) {
	t.Helper()
	for _, f := range set.FilterSet {
		for _, o := range f.ObjectSet {
			switch o.Kind {
			case types.ObjectUpdateKindLeave:
				delete(seen, o.Obj)
				continue
			case types.ObjectUpdateKindEnter:
				seen[o.Obj] = map[string]string{}
			}
			props := seen[o.Obj]
			if props == nil {
				t.Errorf("%s: modified before it entered", o.Obj)
				props = map[string]string{}
				seen[o.Obj] = props
			}
			for _, p := range o.ChangeSet {
				if p.Op == types.PropertyChangeOpRemove || p.Op == types.PropertyChangeOpIndirectRemove {
					delete(props, p.Name)
					continue
				}
				props[p.Name] = encodeVal(t, p.Val)
			}
		}
	}
}

// readSpec reads the spec's objects and properties afresh.
func readSpec(t *testing.T, client *vim25.Client, spec types.PropertyFilterSpec) map[types.ManagedObjectReference]map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[types.ManagedObjectReference]map[string]string{}
	res, err := methods.RetrievePropertiesEx(ctx, client, &types.RetrievePropertiesEx{This: client.ServiceContent.PropertyCollector, SpecSet: []types.PropertyFilterSpec{spec}})
	if err != nil {
		t.Fatal(err)
	}
	for res.Returnval != nil {
		for _, o := range res.Returnval.Objects {
			props := map[string]string{}
			for _, p := range o.PropSet {
				props[p.Name] = encodeVal(t, p.Val)
			}
			out[o.Obj] = props
		}
		if res.Returnval.Token == "" {
			break
		}
		more, err := methods.ContinueRetrievePropertiesEx(ctx, client, &types.ContinueRetrievePropertiesEx{This: client.ServiceContent.PropertyCollector, Token: res.Returnval.Token})
		if err != nil {
			t.Fatal(err)
		}
		res = &types.RetrievePropertiesExResponse{Returnval: &more.Returnval}
	}
	return out
}

func encodeVal(t *testing.T, v any) string {
	t.Helper()
	b, err := xml.Marshal(types.DynamicProperty{Name: "v", Val: v})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// compareSeen requires what a tool holds from its updates to be what a
// fresh read returns.
func compareSeen(t *testing.T, seen, now map[types.ManagedObjectReference]map[string]string) {
	t.Helper()
	a, b := map[string]string{}, map[string]string{}
	for ref, props := range seen {
		for k, v := range props {
			a[ref.Type+":"+ref.Value+" "+k] = v
		}
		a[ref.Type+":"+ref.Value] = "exists"
	}
	for ref, props := range now {
		for k, v := range props {
			b[ref.Type+":"+ref.Value+" "+k] = v
		}
		b[ref.Type+":"+ref.Value] = "exists"
	}
	compareDumps(t, "updates", a, "read", b)
}

// Several edits in a row, with Activity playing minutes between them and a
// tool resizing a VM, leave the vCenter the rebuild path leaves.
func TestInPlaceEditSequenceMatchesRebuild(t *testing.T) {
	since := time.Now().Add(-time.Minute)
	clk := &clock{t: monday9}
	dirA, dirB := t.TempDir(), t.TempDir()
	a := newCtlAt(t, pair(t), dirA, "h", clk.now)
	b := newCtlAt(t, pair(t), dirB, "h", clk.now)
	step := 0
	// the moments each side built hosts and VMs: the start, then each edit
	builds := []time.Time{clk.now()}
	both := func(f func(c *Controller)) {
		wasA, wasB := a.applied().sim, b.applied().sim
		f(a)
		if a.applied().sim != wasA {
			t.Errorf("step %d rebuilt the vCenter; it is to be made in place", step)
		}
		step++
		withRebuild(func() { f(b) })
		if b.applied().sim == wasB {
			t.Fatalf("step %d: the rebuild path did not rebuild", step)
		}
		builds = append(builds, clk.now())
		// at once, as a tool reads it straight after the edit: everything
		// but the task history a rebuild starts again
		compareDumps(t, "in place", withoutTaskHistory(dumpVC(t, a, since, builds...)), "rebuilt", withoutTaskHistory(dumpVC(t, b, since, builds...)))
	}
	if _, err := a.ActivityStart(true); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ActivityStart(true); err != nil {
		t.Fatal(err)
	}
	tick := func(minutes int) {
		for i := 0; i < minutes; i++ {
			clk.add(time.Minute)
			a.lifeStep()
			b.lifeStep()
		}
	}
	resize := func(c *Controller, cluster, vm string, cpus int32, memoryMB int64) {
		client, _ := dumpClient(t, c)
		ref := vmRef(t, c, cluster, vm)
		ctx := context.Background()
		task, err := object.NewVirtualMachine(client, ref).Reconfigure(ctx, types.VirtualMachineConfigSpec{NumCPUs: cpus, MemoryMB: memoryMB})
		if err == nil {
			err = task.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		// the controller keeps what a tool did in its scenario
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			for _, s := range c.applied().sc.VMSizes(cluster) {
				if s.CPUs == int(cpus) && s.MemoryMB == int(memoryMB) {
					return
				}
			}
		}
		t.Fatalf("the controller did not keep the tool's resize of %s", vm)
	}
	tick(3)
	both(func(c *Controller) {
		must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 4, "vms": 2})
	})
	tick(2)
	resize(a, "dc-01/cluster-02", "cluster-02-vm-003", 6, 12288)
	resize(b, "dc-01/cluster-02", "cluster-02-vm-003", 6, 12288)
	both(func(c *Controller) {
		must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-02"}, map[string]any{"n": 2})
	})
	tick(2)
	both(func(c *Controller) {
		must(t, c, "remove-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pick": []string{"esx02"}})
	})
	tick(1)
	both(func(c *Controller) {
		if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
			t.Fatal(err)
		}
	})
	tick(2)
	both(func(c *Controller) {
		must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 3, "vms": 1})
	})
	tick(2)
	// a rebuild forgets the tasks vCenter lists for ten minutes after they
	// end, which the vCenter changed in place keeps: Activity stops, and
	// the comparison waits until they are gone from both
	for _, c := range []*Controller{a, b} {
		if _, err := c.ActivityStop(true); err != nil {
			t.Fatal(err)
		}
	}
	tick(11)
	da := dumpVC(t, a, since, builds...)
	compareDumps(t, "in place", da, "rebuilt", dumpVC(t, b, since, builds...))
	compareSaved(t, dirA, dirB)
	a.Close()
	r := newCtlAt(t, pair(t), dirA, "h", clk.now)
	compareDumps(t, "in place", da, "restarted", dumpVC(t, r, since, append(builds, clk.now())...))
}

// vmRef is the reference of a cluster's VM, by its short name.
func vmRef(t *testing.T, c *Controller, cluster, short string) types.ManagedObjectReference {
	t.Helper()
	for _, refs := range c.applied().sim.Clusters {
		if refs.Cluster.Key != cluster {
			continue
		}
		for i, vm := range refs.Cluster.VMs {
			if vm.Short == short || vm.Name == short {
				return refs.VMs[i]
			}
		}
	}
	t.Fatalf("no VM %s in %s", short, cluster)
	return types.ManagedObjectReference{}
}

// grantAll has a tool give a permission on every cluster and host.
func grantAll(t *testing.T, c *Controller, client *vim25.Client) {
	t.Helper()
	for _, refs := range c.applied().sim.Clusters {
		for _, ref := range append([]types.ManagedObjectReference{refs.Ref}, refs.Hosts...) {
			ref := ref
			_, err := methods.SetEntityPermissions(context.Background(), client, &types.SetEntityPermissions{
				This:       *client.ServiceContent.AuthorizationManager,
				Entity:     ref,
				Permission: []types.Permission{{Entity: &ref, Principal: "monitor@vsphere.local", RoleId: -2, Propagate: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
