package control

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// busy is an environment the forms have changed in every way the document
// has bookkeeping for: a removed cluster, removed hosts, VMs Activity added
// and removed, storage, a fault and rightsizing.
func busy(t *testing.T, dir string) *Controller {
	t.Helper()
	c := newCtl(t, small(t), dir, "t")
	must(t, c, "add-cluster", nil, map[string]any{"count": 2, "hosts": 3, "vms": 2})
	must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
	must(t, c, "remove-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"pick": []string{"esx02"}})
	must(t, c, "add-nfs", nil, nil)
	must(t, c, "add-iscsi", map[string]string{"cluster": "dc-01/cluster-01"}, nil)
	must(t, c, "fault", map[string]string{"preset": "error"}, nil)
	must(t, c, "rightsizing", nil, map[string]any{"idle": 10, "oldSnapshots": 5})
	if _, err := c.RemoveCluster("dc-01/cluster-03"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.recordVM("dc-01/cluster-02", 7, true)
	c.recordVM("dc-01/cluster-02", 2, false)
	c.mu.Unlock()
	// as the next change does: build what Activity recorded
	must(t, c, "domain", nil, map[string]any{"domain": "lab.example.com"})
	return c
}

func configForm(t *testing.T, c *Controller) (doc, base string) {
	t.Helper()
	f, err := c.TaskForm("config", nil, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	return f.Values["yaml"].(string), f.Values["base"].(string)
}

func configPlan(t *testing.T, c *Controller, doc string) *Plan {
	t.Helper()
	p, err := c.TaskPreview("config", params(t, map[string]any{"yaml": doc}), Caller{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func configProblems(p *Plan) []scenario.Problem {
	probs, _ := p.Extra["problems"].([]scenario.Problem)
	return probs
}

func sumText(p *Plan) string {
	var lines []string
	for _, it := range p.Sum {
		lines = append(lines, it.T)
	}
	return strings.Join(lines, "\n") + p.Idle
}

// allIDs is every MoRef and uuid a tool can see, by the object's key.
func allIDs(c *Controller) map[string]string {
	out := map[string]string{}
	r := c.applied()
	for _, ref := range r.sim.Clusters {
		k := ref.Cluster
		out[k.Key] = ref.Ref.Value + " " + k.VsanUUID
		for i, h := range k.Hosts {
			out[h.Key] = ref.Hosts[i].Value + " " + h.NodeUUID + " " + h.HardwareUUID
		}
	}
	for _, cl := range r.topo.Clusters() {
		for _, vm := range cl.VMs {
			out[vm.Key] = fmt.Sprintf("%d %s %s", vm.Serial, vm.UUID, vm.InstanceUUID)
		}
	}
	for _, dc := range r.topo.Datacenters {
		for _, n := range dc.NFS {
			out["nfs/"+n.Spec.Name] = n.UUID
		}
		for _, st := range dc.ISCSI {
			for _, l := range st.LUNs {
				out["lun/"+l.Spec.Name] = l.UUID
			}
		}
	}
	out["vcenter"] = r.topo.InstanceUUID
	return out
}

// Applying the document the page shows, unchanged, does nothing: no
// rebuild, no new ids, no history line. It reads back the same after a
// restart.
func TestConfigDocumentUnchangedIsNothing(t *testing.T) {
	dir := t.TempDir()
	c := busy(t, dir)
	doc, base := configForm(t, c)
	for _, want := range []string{"removed: [dc-01/cluster-03]", "removedHosts: [2]", "addedVMs: [7]", "removedVMs: [2]", "conditions:", "nfs-ds-1", "iscsi-ds-1", "idle: 10", "Not in it: sign-in accounts"} {
		wantContains(t, doc, want)
	}
	for _, not := range []string{"first-password", "auth:", "tls:", "passwordEnv", "administrator@"} {
		if strings.Contains(doc, not) {
			t.Errorf("the document shows %q:\n%s", not, doc)
		}
	}
	p := configPlan(t, c, doc)
	if p.Idle != "The document is valid and the same as the current configuration. Nothing would change." || len(configProblems(p)) > 0 {
		t.Fatalf("plan of the unchanged document: %+v", p)
	}
	ids, sim, hist := allIDs(c), c.applied().sim, len(c.History())
	r, err := c.TaskRun("config", params(t, map[string]any{"yaml": doc, "base": base}), nil, false, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != nil || r.Errors["_"] == "" {
		t.Fatalf("applying the unchanged document: %+v", r)
	}
	if c.applied().sim != sim || len(c.History()) != hist {
		t.Fatal("the unchanged document rebuilt the vCenter or wrote history")
	}
	for k, v := range allIDs(c) {
		if ids[k] != v {
			t.Errorf("%s: %s, was %s", k, v, ids[k])
		}
	}
	c.Close()
	again := newCtl(t, small(t), dir, "t")
	if d2, _ := configForm(t, again); d2 != doc {
		t.Errorf("the document changed across a restart:\n%s\n----\n%s", doc, d2)
	}
}

// The document the page shows, given to a new simulator as -scenario, builds
// the same environment.
func TestConfigDocumentIsAScenarioFile(t *testing.T) {
	c := busy(t, "")
	doc, _ := configForm(t, c)
	sc, err := scenario.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("the document is not a scenario file: %v\n%s", err, doc)
	}
	sc.Auth = small(t).Auth
	fresh := newCtl(t, sc, "", "file")
	if d2, _ := configForm(t, fresh); d2 != doc {
		t.Errorf("a fresh simulator started from the document shows another:\n%s\n----\n%s", doc, d2)
	}
	names := func(c *Controller) string {
		var out []string
		for k := range allIDs(c) {
			out = append(out, k)
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	if a, b := names(c), names(fresh); a != b {
		t.Errorf("not the same objects:\n%s\n%s", a, b)
	}
	if a, b := c.applied().topo.VCenterVersion, fresh.applied().topo.VCenterVersion; a != b {
		t.Errorf("vCenter %v and %v", a, b)
	}
}

// A changed document says what it does, keeps every surviving id, and stays
// applied across a restart.
func TestConfigChangeKeepsIdentities(t *testing.T) {
	dir := t.TempDir()
	c := busy(t, dir)
	doc, base := configForm(t, c)
	ids := allIDs(c)
	// one more cluster in dc-01, more threads on cluster-01's hosts, and a
	// different idle share
	edited := strings.Replace(doc, "    clusters: 3\n", "    clusters: 4\n", 1)
	edited = strings.Replace(edited, "idle: 10", "idle: 20", 1)
	edited = strings.Replace(edited, "  - key: dc-01/cluster-01\n", "  - key: dc-01/cluster-01\n    host:\n      threads: 48\n", 1)
	if edited == doc || strings.Count(edited, "threads: 48") != 1 {
		t.Fatalf("the edits did not apply:\n%s", edited)
	}
	p := configPlan(t, c, edited)
	if probs := configProblems(p); len(probs) > 0 {
		t.Fatalf("%v\n%s", probs, edited)
	}
	sum := sumText(p)
	wantContains(t, sum, "**cluster-04 is added**")
	wantContains(t, sum, "**The defaults for every cluster** change: vms.rightsizing.idle 10 to 20.")
	wantContains(t, sum, "**cluster-01** changes: host.threads set to 48.")
	wantContains(t, sum, "Tools that are signed in are signed out")
	wantContains(t, sum, "Anything not listed stays as it is.")
	if p.Confirm != nil || p.Extra["danger"] != 0 {
		t.Errorf("nothing is removed, yet it asks: %+v", p.Confirm)
	}
	r, err := c.TaskRun("config", params(t, map[string]any{"yaml": edited, "base": base}), nil, false, Caller{})
	if err != nil || r.Outcome == nil {
		t.Fatalf("%+v %v", r, err)
	}
	wantContains(t, history(c), "Applied a new configuration from the YAML page:")
	after := allIDs(c)
	for k, v := range ids {
		if after[k] != v {
			t.Errorf("%s: %s, was %s", k, after[k], v)
		}
	}
	if _, ok := after["dc-01/cluster-04"]; !ok {
		t.Error("cluster-04 was not added")
	}
	now, _ := configForm(t, c)
	if p := configPlan(t, c, edited); p.Idle == "" {
		t.Errorf("the page does not show what was applied: %s", sumText(p))
	}
	c.Close()
	again := newCtl(t, small(t), dir, "t")
	if d2, _ := configForm(t, again); d2 != now {
		t.Errorf("not kept across a restart:\n%s\n----\n%s", now, d2)
	}
	for k, v := range allIDs(again) {
		if after[k] != v {
			t.Errorf("after a restart %s: %s, was %s", k, v, after[k])
		}
	}
}

// Problems come back with their lines, in words; nothing is applied.
func TestConfigProblems(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	lineOf := func(text, s string) int {
		for i, l := range strings.Split(text, "\n") {
			if strings.Contains(l, s) {
				return i + 1
			}
		}
		t.Fatalf("%q not in\n%s", s, text)
		return 0
	}
	check := func(name, text, key, msg string, line int) {
		t.Helper()
		p := configPlan(t, c, text)
		for _, pr := range configProblems(p) {
			if pr.Line == line && pr.Key == key && strings.Contains(pr.Msg, msg) {
				if p.Extra["valid"] != nil || !strings.Contains(p.Idle, "Fix the") {
					t.Errorf("%s: a document with problems looks valid: %+v", name, p)
				}
				r, err := c.TaskRun("config", params(t, map[string]any{"yaml": text}), nil, false, Caller{})
				if err != nil || r.Outcome != nil || r.Errors["yaml"] == "" {
					t.Errorf("%s: applied anyway: %+v %v", name, r, err)
				}
				return
			}
		}
		t.Errorf("%s: want line %d %s %q; got %+v", name, line, key, msg, configProblems(p))
	}
	bad := strings.Replace(doc, "    threads: 16\n", "    threads: 16\n    speed: 3\n", 1)
	check("unknown key", bad, "defaults.host.speed", `There is no setting "speed" here.`, lineOf(bad, "speed: 3"))
	bad = strings.Replace(doc, "  hosts: 4\n", "  hosts: 1\n", 1)
	check("too few hosts", bad, "defaults.hosts", "Hosts must be at least 3", lineOf(bad, "hosts: 1"))
	bad = strings.Replace(doc, "seed: small", "seed: other", 1)
	check("seed", bad, "seed", "cannot be changed here", lineOf(bad, "seed: other"))
	bad = doc + "auth:\n  users:\n    - name: someone\n      passwordEnv: SOME_PASSWORD\n"
	check("auth", bad, "auth", "the Users screen changes them", lineOf(bad, "auth:"))
	bad = doc + "tls:\n  keyFile: /etc/key.pem\n  certFile: /etc/cert.pem\n"
	check("tls", bad, "tls", "the Security screen changes it", lineOf(bad, "tls:"))
	// an unknown setting does not hide the other problems
	bad = strings.Replace(strings.Replace(doc, "    threads: 16\n", "    threads: 16\n    speed: 3\n", 1), "  hosts: 4\n", "  hosts: 1\n", 1)
	check("both, unknown", bad, "defaults.host.speed", "no setting", lineOf(bad, "speed: 3"))
	check("both, hosts", bad, "defaults.hosts", "Hosts must be at least 3", lineOf(bad, "hosts: 1"))
	check("too big", doc+"#"+strings.Repeat("x", maxConfigBytes), "", "more than this page takes", 1)
	check("not yaml", "seed: [", "", "not closed", 1)
}

// A document that removes inventory asks first, whether now or later, and
// the server holds to that.
func TestConfigRemovalAsksFirst(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 3, "vms": 1})
	doc, _ := configForm(t, c)
	// listed under removed, with its settings still there: refused, on the line
	kept := doc + "removed: [dc-01/cluster-02]\n"
	p := configPlan(t, c, kept)
	if probs := configProblems(p); len(probs) != 1 || !strings.Contains(probs[0].Msg, "Delete this entry to remove the cluster") || probs[0].Key != "clusters[dc-01/cluster-02]" {
		t.Errorf("%+v", probs)
	}
	// and with them gone
	var lines []string
	skip := false
	for _, l := range strings.Split(doc, "\n") {
		switch {
		case l == "  - key: dc-01/cluster-02":
			skip = true
			continue
		case skip && (strings.HasPrefix(l, "    ") || l == ""):
			continue
		}
		skip = false
		lines = append(lines, l)
	}
	edited := strings.Join(lines, "\n") + "\n"
	if strings.HasSuffix(strings.TrimSpace(edited), "clusters:") {
		edited = strings.TrimSuffix(strings.TrimSpace(edited), "clusters:")
	}
	edited += "removed: [dc-01/cluster-02]\n"
	p = configPlan(t, c, edited)
	if len(configProblems(p)) > 0 {
		t.Fatalf("%v\n%s", configProblems(p), edited)
	}
	wantContains(t, sumText(p), "**cluster-02 is removed:** its 3 hosts and 3 VMs disappear")
	if p.Go != "Apply and remove…" || p.Extra["danger"] != 1 {
		t.Errorf("go %q extra %v", p.Go, p.Extra)
	}
	ids, sim := allIDs(c), c.applied().sim
	raw := params(t, map[string]any{"yaml": edited})
	r, err := c.TaskRun("config", raw, nil, false, Caller{})
	if err != nil || r.Confirm == nil || r.Outcome != nil {
		t.Fatalf("right away, not confirmed: %+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "cluster-02 is removed")
	at := c.now().Add(30 * time.Minute)
	r, err = c.TaskRun("config", raw, &at, false, Caller{})
	if err != nil || r.Confirm == nil || r.Scheduled != nil {
		t.Fatalf("later, not confirmed: %+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "It will happen at {{time:")
	if c.applied().sim != sim || len(c.sched) != 0 {
		t.Fatal("something happened before it was confirmed")
	}
	r, err = c.TaskRun("config", raw, &at, true, Caller{})
	if err != nil || r.Scheduled == nil {
		t.Fatalf("later, confirmed: %+v %v", r, err)
	}
	if c.applied().sim != sim {
		t.Fatal("scheduling made the change")
	}
	// confirmed when it was scheduled: Do it now does not ask again
	done, err := c.ScheduledNow(r.Scheduled.ID)
	if err != nil || done.Confirm != nil || done.Outcome == nil {
		t.Fatalf("do it now: %+v %v", done, err)
	}
	wantContains(t, done.Outcome.Done, "inventory removed")
	after := allIDs(c)
	if _, ok := after["dc-01/cluster-02"]; ok {
		t.Error("cluster-02 is still there")
	}
	for k, v := range after {
		if ids[k] != v {
			t.Errorf("%s: %s, was %s", k, v, ids[k])
		}
	}
}

// Slowness and faults in a document switch on in place: no rebuild, tools
// stay signed in, and the page says so.
func TestConfigConditionsChangeInPlace(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	edited := doc + "conditions:\n  - kind: slow\n    which: inv\n    fixedMs: 250\n"
	p := configPlan(t, c, edited)
	sum := sumText(p)
	wantContains(t, sum, "**Switched on:** Requests for lists of clusters, hosts and VMs take about 250 ms longer.")
	wantContains(t, sum, "Tools stay signed in.")
	sim := c.applied().sim
	r, err := c.TaskRun("config", params(t, map[string]any{"yaml": edited}), nil, false, Caller{})
	if err != nil || r.Outcome == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if c.applied().sim != sim {
		t.Error("a condition rebuilt the vCenter")
	}
	now, _ := configForm(t, c)
	wantContains(t, now, "id: 1")
	if p := configPlan(t, c, now); p.Idle == "" {
		t.Errorf("the applied document is not the same as itself: %s", sumText(p))
	}
}

// The page says when someone changed the configuration elsewhere after it
// was opened.
func TestConfigSaysWhenChangedElsewhere(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, base := configForm(t, c)
	must(t, c, "domain", nil, map[string]any{"domain": "lab.example.com"})
	p, err := c.TaskPreview("config", params(t, map[string]any{"yaml": doc, "base": base}), Caller{})
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, sumText(p), "changed on another screen after this page was opened")
	wantContains(t, sumText(p), "**The DNS domain** changes from lab.example.com to sim.invalid")
}

func TestConfigExtraIsJSON(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	p := configPlan(t, c, "seed: [")
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, string(b), `"problems":[{"line":1,"msg":`)
}

// A datastore taken out is said once, as removed, not field by field.
func TestConfigRemovedDatastoreSaidOnce(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-nfs", nil, nil)
	doc, _ := configForm(t, c)
	var lines []string
	skip := false
	for _, l := range strings.Split(doc, "\n") {
		if l == "    nfs:" {
			skip = true
			continue
		}
		if skip && strings.HasPrefix(l, "      ") {
			continue
		}
		skip = false
		lines = append(lines, l)
	}
	p := configPlan(t, c, strings.Join(lines, "\n"))
	if probs := configProblems(p); len(probs) > 0 {
		t.Fatalf("%+v", probs)
	}
	s := sumText(p)
	if !strings.Contains(s, "is removed") || strings.Contains(s, "NFS datastore") || strings.Contains(s, "no longer set") {
		t.Errorf("%s", s)
	}
}
