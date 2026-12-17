package control

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"

	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// cut drops the lines of a document from the one equal to from up to the
// next line indented no deeper than it.
func cut(doc, from string) string {
	var out []string
	skip, depth := false, 0
	for _, l := range strings.Split(doc, "\n") {
		ind := len(l) - len(strings.TrimLeft(l, " "))
		if l == from {
			skip, depth = true, ind
			continue
		}
		if skip && l != "" && ind > depth {
			continue
		}
		skip = false
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// A document that removes something asks once, when it is scheduled. Once
// confirmed it runs at its time as it is then, without asking again, as
// long as it removes no more than was agreed to.
func TestScheduledConfigRunsAtItsTime(t *testing.T) {
	ck := &clock{t: time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)}
	c := newCtlAt(t, small(t), "", "t", ck.now)
	must(t, c, "add-nfs", nil, map[string]any{"name": "nfs-a", "server": "10.0.0.5", "path": "/exports/a", "cluster": "all"})
	doc, base := configForm(t, c)
	edited := cut(doc, "    nfs:")
	if strings.Contains(edited, "nfs-a") {
		t.Fatalf("not cut:\n%s", edited)
	}
	raw := params(t, map[string]any{"yaml": edited, "base": base})
	at := ck.now().Add(30 * time.Minute)
	r, err := c.TaskRun("config", raw, &at, false, Caller{})
	if err != nil || r.Confirm == nil || r.Scheduled != nil {
		t.Fatalf("no box: %+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "The datastore nfs-a is removed")
	if r, err = c.TaskRun("config", raw, &at, true, Caller{}); err != nil || r.Scheduled == nil {
		t.Fatalf("confirmed schedule: %+v %v", r, err)
	}
	if _, ok := allIDs(c)["nfs/nfs-a"]; !ok {
		t.Fatal("scheduling removed nfs-a")
	}
	ck.add(31 * time.Minute)
	c.fire(r.Scheduled.ID)
	if len(c.Home().Scheduled) != 0 {
		t.Fatalf("still listed: %+v\n%s", c.Home().Scheduled, history(c))
	}
	if _, ok := allIDs(c)["nfs/nfs-a"]; ok {
		t.Fatalf("nfs-a is still there\n%s", history(c))
	}
}

// An iSCSI LUN is the cluster's: the registry allocates it by cluster and
// name. The same name moved to another cluster is a new datastore, so the
// document removes one (and asks first) and adds one.
func TestConfigMovedLUNIsRemovedAndAdded(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 3, "vms": 1})
	sc := Strip(c.applied().sc)
	sc.Datacenters[0].ISCSI = []scenario.ISCSIStorage{iscsiFor("dc-01/cluster-01")}
	doc, err := scenario.Document(sc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := applyConfig(t, c, string(doc)); r.Outcome == nil {
		t.Fatalf("adding the LUN: %+v", r)
	}
	ids := allIDs(c)
	sc.Datacenters[0].ISCSI = []scenario.ISCSIStorage{iscsiFor("dc-01/cluster-02")}
	doc, _ = scenario.Document(sc, nil)
	p := configPlan(t, c, string(doc))
	if len(configProblems(p)) > 0 {
		t.Fatalf("%v", configProblems(p))
	}
	text := sumText(p)
	wantContains(t, text, "**The datastore lun-a is removed.**")
	wantContains(t, text, "**The datastore lun-a is added.**")
	if p.Extra["danger"] != 1 || p.Go != "Apply and remove…" {
		t.Fatalf("danger %v go %q\n%s", p.Extra["danger"], p.Go, text)
	}
	r, err := c.TaskRun("config", params(t, map[string]any{"yaml": string(doc)}), nil, false, Caller{})
	if err != nil || r.Confirm == nil {
		t.Fatalf("not asked: %+v %v", r, err)
	}
	if r := applyConfig(t, c, string(doc)); r.Outcome == nil {
		t.Fatalf("moving the LUN: %+v", r)
	}
	after := allIDs(c)
	if after["lun/lun-a"] == ids["lun/lun-a"] {
		t.Error("the moved LUN kept its id")
	}
	// everything else stays
	for k, v := range after {
		if old, ok := ids[k]; ok && old != v && k != "lun/lun-a" {
			t.Errorf("%s moved: %s, was %s", k, v, old)
		}
	}
}

func iscsiFor(cluster string) scenario.ISCSIStorage {
	return scenario.ISCSIStorage{Cluster: cluster,
		Adapters: []scenario.ISCSIAdapter{{Name: "adapter-1", Kind: "software"}},
		Targets:  []scenario.ISCSITarget{{Name: "array", Address: "iscsi.example.test", IQN: "iqn.2026-01.test.example:array", Port: 3260}},
		LUNs: []scenario.ISCSILUN{{Name: "lun-a", Target: "array", Number: 1, Capacity: 1 << 40, FreeSpace: 10 << 30,
			Paths: []scenario.ISCSIPath{{Adapter: "adapter-1", State: "active"}}}}}
}

// Giving up a local disk removes a local VMFS datastore on every host: the
// plan says so and asks first, like any other removal.
func TestConfigLocalDatastoresAskFirst(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	edited := strings.Replace(doc, "    localDevices: 1\n", "    localDevices: 0\n", 1)
	if edited == doc {
		t.Fatal("no localDevices line")
	}
	p := configPlan(t, c, edited)
	if p.Extra["danger"] != 1 || p.Go != "Apply and remove…" {
		t.Fatalf("no confirmation: %s", sumText(p))
	}
	r, err := c.TaskRun("config", params(t, map[string]any{"yaml": edited}), nil, false, Caller{})
	if err != nil || r.Confirm == nil || r.Outcome != nil {
		t.Fatalf("applied without asking: %+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "loses 4 local VMFS datastores")
}

// Every object a tool sees is in the comparison: a datacenter that goes
// takes its switch and port groups with it, and the sentences account for
// every id removed.
func TestRemovalsCoverEverythingServed(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	two := clone(c.applied().sc)
	dc2 := two.Datacenters[0]
	dc2.Name = "dc-02"
	dc2.NFS = nil
	two.Datacenters = append(two.Datacenters, dc2)
	one := clone(c.applied().sc)
	if err := two.Validate(); err != nil {
		t.Fatal(err)
	}
	_ = one.Validate()
	before := topology.Generate(clone(two), c.reg.Clone())
	after := topology.Generate(clone(one), c.reg.Clone())
	ids, items := removals(two, before, after)
	text := ""
	for _, it := range items {
		text += it.T + "\n"
	}
	for _, want := range []string{"datacenter:dc-02", "vds:dc-02/vds-01", "portgroup:dc-02/pg-vm", "cluster:dc-02/cluster-01", "vsan:dc-02/cluster-01"} {
		found := false
		for _, id := range ids {
			found = found || id == want
		}
		if !found {
			t.Errorf("%s not removed: %v", want, ids)
		}
	}
	wantContains(t, text, "**The datacenter dc-02 is removed**, with its distributed switch vds-01 and 4 port groups")
	if strings.Contains(text, "Also removed") {
		t.Errorf("something was not said in its own words:\n%s", text)
	}
}

// moRefs is every cluster, host and VM MoRef the running vCenter serves,
// by the object's key.
func moRefs(c *Controller) map[string]string {
	out := map[string]string{}
	for _, ref := range c.applied().sim.Clusters {
		out[ref.Cluster.Key] = ref.Ref.Value
		for i, h := range ref.Cluster.Hosts {
			out[h.Key] = ref.Hosts[i].Value
		}
		for i, vm := range ref.Cluster.VMs {
			out[vm.Key] = ref.VMs[i].Value
		}
	}
	return out
}

func applyConfig(t *testing.T, c *Controller, doc string) *RunResult {
	t.Helper()
	raw := params(t, map[string]any{"yaml": doc})
	r, err := c.TaskRun("config", raw, nil, false, Caller{})
	if err == nil && r.Confirm != nil {
		r, err = c.TaskRun("config", raw, nil, true, Caller{})
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Replacing some or every host of a cluster while its VMs stay applies on
// the running simulator, as it does on a fresh start, and the VMs and the
// hosts that stay keep their MoRefs and uuids.
func TestConfigReplacesHostsKeepingVMs(t *testing.T) {
	for name, removed := range map[string]string{"every host": "[1, 2, 3, 4]", "two of four": "[1, 2]"} {
		t.Run(name, func(t *testing.T) {
			c := newCtl(t, small(t), "", "t")
			doc, _ := configForm(t, c)
			n := strings.Count(removed, ",") + 1
			edited := strings.Replace(doc, "seed: small\n", fmt.Sprintf("seed: small\nclusters:\n  - key: dc-01/cluster-01\n    hosts: %d\n    removedHosts: %s\n", 4+n, removed), 1)
			p := configPlan(t, c, edited)
			if len(configProblems(p)) > 0 || p.Extra["valid"] != true {
				t.Fatalf("%v\n%s", configProblems(p), sumText(p))
			}
			ids, refs := allIDs(c), moRefs(c)
			r := applyConfig(t, c, edited)
			if r.Outcome == nil || r.Failed {
				t.Fatalf("not applied: %+v %+v", r, c.failure)
			}
			after, afterRefs := allIDs(c), moRefs(c)
			kept := 0
			for k, v := range ids {
				if w, ok := after[k]; ok {
					kept++
					if w != v || afterRefs[k] != refs[k] {
						t.Errorf("%s: %s %s, was %s %s", k, w, afterRefs[k], v, refs[k])
					}
				}
			}
			for _, vm := range c.applied().topo.Clusters()[0].VMs {
				if _, ok := ids[vm.Key]; !ok {
					t.Errorf("%s is new", vm.Key)
				}
			}
			if kept == 0 {
				t.Fatal("nothing compared")
			}
		})
	}
}

// A failed document goes back to its own page, and the draft is not kept
// in the failure the simulator stores.
func TestConfigFailureKeepsNoDraft(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	raw := params(t, map[string]any{"yaml": "seed: small\n# secret-looking-text\n", "base": "x"})
	c.mu.Lock()
	c.fail("Apply a new configuration", invalid("broken"), "config", raw, taskRoute("config", raw))
	f := *c.failure
	c.mu.Unlock()
	if f.Route != "/config" {
		t.Errorf("route %q", f.Route)
	}
	if strings.Contains(string(f.Params), "secret-looking-text") || strings.Contains(history(c), "secret-looking-text") {
		t.Errorf("the draft was kept: %s", f.Params)
	}
}

func problemText(p *Plan) string {
	var out []string
	for _, pr := range configProblems(p) {
		out = append(out, fmt.Sprintf("%d %s %s", pr.Line, pr.Key, pr.Msg))
	}
	return strings.Join(out, "\n")
}

// Auth and TLS brought in by a merge key are refused like written ones,
// and nothing pasted under them is quoted back.
func TestConfigRefusesMergedSecrets(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	for name, text := range map[string]string{
		"merged auth":     doc + "<<: {auth: {users: [{name: someone, password: hunter2-pasted}]}}\n",
		"wrong-kind tls":  doc + "tls: {keyFile: [hunter2-pasted]}\n",
		"anchored merge":  "x: &m {auth: {users: hunter2-pasted}}\n" + doc + "<<: *m\n",
		"auth, wrong key": doc + "auth: {users: 12345678, extra: hunter2-pasted}\n",
	} {
		p := configPlan(t, c, text)
		got := problemText(p)
		if strings.Contains(got, "hunter2") || p.Extra["valid"] != nil {
			t.Errorf("%s: %s", name, got)
		}
		if !strings.Contains(got, "not part of this document") {
			t.Errorf("%s: not refused: %s", name, got)
		}
	}
}

// A licensing manager address with a user and password in it is refused,
// as the Licensing screen refuses it, without repeating it.
func TestConfigLicensingURLRules(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	text := doc + "licensing:\n  manager:\n    identity: 6f1c2a4e-0000-4000-8000-000000000001\n    url: https://admin:hunter2-pasted@ops.example.test\n"
	p := configPlan(t, c, text)
	got := problemText(p)
	if !strings.Contains(got, "licensing.manager.url") || !strings.Contains(got, "no user name, password") || strings.Contains(got, "hunter2") {
		t.Errorf("%s", got)
	}
	ok := strings.Replace(text, "admin:hunter2-pasted@", "", 1)
	if p := configPlan(t, c, ok); len(configProblems(p)) > 0 {
		t.Errorf("a good address was refused: %s", problemText(p))
	}
}

// quickly runs f, whose own checks hold in every build, and fails when it
// took too long. Three seconds is the speed check, on an ordinary build only:
// the race detector's instrumentation makes the same work several times
// slower, so under it only the watchdog is left, for work that is no longer
// bounded at all (#108). The watchdog is active in both builds: f that has
// not returned by then fails the test there and is not waited for.
func quickly(t *testing.T, name string, f func()) {
	t.Helper()
	limit := 3 * time.Second
	if raceEnabled {
		limit = watchdog
	}
	d, done := finishes(watchdog, f)
	if !done {
		t.Fatalf("%s had not returned after %v", name, d)
	}
	if d > limit {
		t.Errorf("%s took %v, over %v", name, d, limit)
	}
}

// A short document asking for an enormous inventory, and one with thousands
// of mistakes, both come back quickly with a plain message.
func TestConfigBoundsWork(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	huge := strings.Replace(doc, "    clusters: 1\n", "    clusters: 4000000000\n", 1)
	quickly(t, "enormous inventory", func() {
		got := problemText(configPlan(t, c, huge))
		if !strings.Contains(got, "the simulator builds at most 1,000,000") {
			t.Errorf("%s", got)
		}
	})
	var b strings.Builder
	b.WriteString(doc + "clusters:\n")
	for i := 0; i < 4000; i++ {
		fmt.Fprintf(&b, "  - key: dc-01/cluster-01\n    nope%d: 1\n", i)
	}
	quickly(t, "thousands of problems", func() {
		p := configPlan(t, c, b.String())
		probs := configProblems(p)
		if len(probs) > 51 || !strings.Contains(probs[len(probs)-1].Msg, "more problems") {
			t.Errorf("%d problems, last %+v", len(probs), probs[len(probs)-1])
		}
	})
}

// The page takes any configuration a screen can save: the cap is reported
// in MiB, a screen cannot save a configuration past it, and one already
// past it can still be made smaller.
func TestConfigSizeBudget(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	p := configPlan(t, c, doc+"#"+strings.Repeat("x", maxConfigBytes))
	if got := problemText(p); !strings.Contains(got, "bytes more than this page takes (1 MiB, 1,048,576 bytes)") {
		t.Errorf("%s", got)
	}
	// one byte over does not read as the same size as the cap
	if got := tooLarge(maxConfigBytes + 1); !strings.Contains(got, "1,048,577 bytes, 1 byte more than this page takes") {
		t.Errorf("%s", got)
	}
	form, err := c.TaskForm("add-nfs", nil, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["edit"], form.Values["folder"] = true, "/"+strings.Repeat("x", maxNFSPath)
	if p, err := c.TaskRun("add-nfs", params(t, form.Values), nil, false, Caller{}); err != nil || p.Errors["folder"] == "" {
		t.Errorf("a folder longer than a path was accepted: %+v %v", p, err)
	}
	big := clone(c.applied().sc)
	big.Datacenters[0].NFS = nil
	for i := 0; i < 300; i++ {
		big.Datacenters[0].NFS = append(big.Datacenters[0].NFS, scenarioNFS(i, strings.Repeat("y", 4000)))
	}
	if err := fitsConfig(c.applied().sc, big); err == nil || !strings.Contains(err.Error(), "bytes more than it can be (1 MiB)") {
		t.Errorf("too big a configuration fits: %v", err)
	}
	smaller := clone(big)
	smaller.Datacenters[0].NFS = smaller.Datacenters[0].NFS[:299]
	if err := fitsConfig(big, smaller); err != nil {
		t.Errorf("making a too-big configuration smaller was refused: %v", err)
	}
}

func scenarioNFS(i int, tail string) scenario.NFSDatastore {
	return scenario.NFSDatastore{Name: fmt.Sprintf("nfs-%d", i), RemoteHost: "10.0.0.5", RemotePath: "/exports/" + tail, Capacity: 1 << 40, FreeSpace: 1 << 39}
}
