package control

import (
	"maps"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/life"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

func TestRightsizingTaskValidation(t *testing.T) {
	sc := lively(t)
	key := "dc-01/cluster-01"
	sc.Clusters = []scenario.ClusterOverride{{Key: key, RemovedVMs: []int{3}, AddedVMs: []int{45}, VMHigh: 46}}
	c := newCtl(t, sc, "", "rightsizing-validation")
	for _, tc := range []struct {
		name, field, message string
		values               map[string]any
	}{
		{"missing share", "idle", "whole number", map[string]any{"idle": nil}},
		{"fractional share", "idle", "whole number", map[string]any{"idle": 1.5}},
		{"negative share", "_", "vms.rightsizing.idle", map[string]any{"idle": -1}},
		{"share above 100", "_", "vms.rightsizing.oversized", map[string]any{"oversized": 101}},
		{"sum above 100", "_", "add up to 101%", map[string]any{"idle": 50, "undersized": 51}},
		{"missing age", "min", "whole number", map[string]any{"min": ""}},
		{"fractional age", "max", "whole number", map[string]any{"max": "30.5"}},
		{"age below 1", "_", "snapshotAgeDays", map[string]any{"min": 0}},
		{"age above 3650", "_", "snapshotAgeDays", map[string]any{"max": 3651}},
		{"reversed range", "_", "min no more than max", map[string]any{"min": 100, "max": 99}},
		{"unknown role", "pins", "valid role", map[string]any{"pins": map[int]string{1: "large"}}},
		{"VM removed by Activity", "pins", "VM 3 no longer exists", map[string]any{"pins": map[int]string{3: "idle"}}},
		{"number reserved but never added", "pins", "VM 46 no longer exists", map[string]any{"pins": map[int]string{46: "normal"}}},
		{"number outside the cluster", "pins", "VM 99 no longer exists", map[string]any{"pins": map[int]string{99: "idle"}}},
		{"invalid pin while following", "pins", "VM 99 no longer exists", map[string]any{"follow": true, "pins": map[int]string{99: "idle"}}},
		{"defaults cannot pin", "_", "Only a cluster", map[string]any{"cluster": "", "pins": map[int]string{1: "idle"}}},
		{"defaults cannot inherit", "_", "Only a cluster", map[string]any{"cluster": "", "follow": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]any{"follow": false}
			maps.Copy(values, tc.values)
			r := do(t, c, "rightsizing", map[string]string{"cluster": key}, values)
			if r.Outcome != nil || r.Scheduled != nil {
				t.Fatalf("invalid change accepted: %+v", r)
			}
			wantContains(t, r.Errors[tc.field], tc.message)
		})
	}
	must(t, c, "rightsizing", map[string]string{"cluster": key}, map[string]any{"pins": map[int]string{45: "normal"}})
	if c.applied().sc.VMRoles(key)[45] != "normal" {
		t.Fatal("could not pin a VM added by Activity")
	}
	form, err := c.TaskForm("rightsizing", map[string]string{"cluster": key}, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["follow"], form.Values["idle"], form.Values["oversized"] = false, "1.5", 100
	form.Values["min"] = 0
	p, err := c.TaskPreview("rightsizing", params(t, form.Values), Caller{})
	if err != nil || p.Idle == "" || p.Extra == nil {
		t.Fatalf("invalid draft preview: %+v, %v", p, err)
	}
	counts := p.Extra["counts"].(map[string]int)
	if counts["oversized"] != 39 || counts["normal"] != 1 || counts["idle"] != 0 {
		t.Errorf("preview with an invalid share and age: %+v", counts)
	}
}

func TestRightsizingTaskPreviewScheduleAndRestart(t *testing.T) {
	clk := &clock{t: monday9}
	dir := t.TempDir()
	sc := lively(t)
	sc.Defaults.VMs.Rightsizing = &scenario.Rightsizing{Idle: 30}
	own := "dc-01/cluster-02"
	sc.Clusters = []scenario.ClusterOverride{{Key: own, ClusterSpec: scenario.ClusterSpec{VMs: scenario.VMSpec{Rightsizing: &scenario.Rightsizing{PoweredOff: 100}}}}}
	c := newCtlAt(t, sc, dir, "rightsizing-persistence", clk.now)
	key := "dc-01/cluster-01"
	q := map[string]string{"cluster": key}
	type vmIdentity struct{ ref, uuid, instance, namespace, role string }
	identities := func(c *Controller) map[string]vmIdentity {
		m := map[string]vmIdentity{}
		for _, cl := range c.applied().sim.Clusters {
			for i, vm := range cl.Cluster.VMs {
				m[vm.Key] = vmIdentity{cl.VMs[i].Value, vm.UUID, vm.InstanceUUID, vm.NamespaceUUID, vm.Role}
			}
		}
		return m
	}
	before := identities(c)
	form, err := c.TaskForm("rightsizing", nil, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["oldSnapshots"], form.Values["min"], form.Values["max"] = "50", 30, 60
	raw := params(t, form.Values)
	plan, err := c.TaskPreview("rightsizing", raw, Caller{})
	if err != nil || plan.Extra["counts"] == nil {
		t.Fatalf("preview: %+v, %v", plan, err)
	}
	at := clk.now().Add(5 * time.Minute)
	scheduled, err := c.TaskRun("rightsizing", raw, &at, false, Caller{})
	if err != nil || scheduled.Scheduled == nil || scheduled.Dest != "/clusters" {
		t.Fatalf("schedule: %+v, %v", scheduled, err)
	}
	if !maps.Equal(before, identities(c)) || c.applied().sc.Defaults.VMs.Rightsizing.OldSnapshots != 0 {
		t.Fatal("scheduling changed inventory or settings")
	}
	if run, err := c.ScheduledNow(scheduled.Scheduled.ID); err != nil || run.Outcome == nil {
		t.Fatalf("do it now: %+v, %v", run, err)
	}
	detail, _ := c.Cluster(key)
	if !detail.Rightsizing.Follow || !maps.Equal(plan.Extra["counts"].(map[string]int), detail.Rightsizing.Counts) {
		t.Fatalf("default preview disagrees with the result: %+v vs %+v", plan.Extra, detail.Rightsizing)
	}
	ownDetail, _ := c.Cluster(own)
	if ownDetail.Rightsizing.Follow || ownDetail.Rightsizing.Counts["poweredOff"] != ownDetail.VMs {
		t.Fatalf("the overriding cluster changed: %+v", ownDetail.Rightsizing)
	}
	stable, changed := 0, 0
	for k, after := range identities(c) {
		was := before[k]
		if was.role == after.role {
			stable++
		} else {
			changed++
		}
		was.role = after.role
		if was != after {
			t.Errorf("%s changed identity after saving rightsizing", k)
		}
	}
	if stable == 0 || changed == 0 {
		t.Fatalf("expected both kept and changed roles: %d and %d", stable, changed)
	}
	must(t, c, "rightsizing", q, map[string]any{"follow": false, "idle": 100, "oldSnapshots": 0, "min": 90, "max": 94, "pins": map[int]string{1: "normal"}})
	detail, _ = c.Cluster(key)
	if detail.Rightsizing.Follow || detail.Rightsizing.Counts["normal"] != 1 || detail.Rightsizing.Age.Min != 90 {
		t.Fatalf("cluster override was not applied: %+v", detail.Rightsizing)
	}
	must(t, c, "rightsizing", q, map[string]any{"follow": true, "idle": "ignored"})
	detail, _ = c.Cluster(key)
	if !detail.Rightsizing.Follow || detail.Rightsizing.Age.Min != 30 || detail.Rightsizing.Pins[0].Pin != "normal" {
		t.Fatalf("inheritance failed to drop the override and keep the pin: %+v", detail.Rightsizing)
	}
	must(t, c, "rightsizing", q, map[string]any{"pins": map[int]string{}})
	for _, line := range []string{"Changed the rightsizing defaults.", "Changed rightsizing for cluster-01"} {
		found := false
		for _, event := range c.timeline {
			if len(event.Text) >= len(line) && event.Text[:len(line)] == line {
				found = true
			}
		}
		if !found {
			t.Errorf("history lacks %q", line)
		}
	}
	last := identities(c)
	c.Close()
	again := newCtlAt(t, sc, dir, "rightsizing-persistence", clk.now)
	if !maps.Equal(last, identities(again)) {
		t.Error("roles or identities changed across restart")
	}
	rs := again.applied().sc.Defaults.VMs.Rightsizing
	if rs.OldSnapshots != 50 || rs.SnapshotAge().Min != 30 || len(again.applied().sc.VMRoles(key)) != 0 {
		t.Fatalf("saved scenario did not round-trip: %+v", again.applied().sc)
	}
}

func TestRightsizingScheduledPinRecheckedAfterVMGoesAway(t *testing.T) {
	clk := &clock{t: monday9}
	c := newCtlAt(t, lively(t), "", "rightsizing-stale-pin", clk.now)
	key := "dc-01/cluster-01"
	form, err := c.TaskForm("rightsizing", map[string]string{"cluster": key}, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["pins"] = map[int]string{1: "idle"}
	at := clk.now().Add(time.Hour)
	r, err := c.TaskRun("rightsizing", params(t, form.Values), &at, false, Caller{})
	if err != nil || r.Scheduled == nil {
		t.Fatalf("schedule: %+v, %v", r, err)
	}
	if _, err := c.applied().sim.Life().RemoveVM(key, 0); err != nil {
		t.Fatal(err)
	}
	result, err := c.ScheduledNow(r.Scheduled.ID)
	if err != nil || !result.Failed || c.failure == nil {
		t.Fatalf("run after removal: %+v, %v", result, err)
	}
	wantContains(t, c.failure.Why, "VM 1 no longer exists")
	if c.failure.Route != "/cluster/"+key+"/rightsizing" {
		t.Errorf("retry route = %q", c.failure.Route)
	}
}

func TestRightsizingChangeSettlesActivityOnNewRoleVMs(t *testing.T) {
	clk := &clock{t: monday9}
	c := newCtlAt(t, lively(t), "", "rightsizing-life", clk.now)
	startActivity(t, c)
	quiet(t, c)
	key := "dc-01/cluster-01"
	w := c.applied().sim.Life()
	off := w.PowerOff(key, 0)
	backup := w.VMNames(key)[1]
	if off != "cluster-01-vm-001" || backup != "cluster-01-vm-002" {
		t.Fatalf("unexpected VM names: %q, %q", off, backup)
	}
	if err := w.SnapshotVM(key, backup); err != nil {
		t.Fatal(err)
	}
	c.life.State.Off = append(c.life.State.Off, life.OffVM{Cluster: key, VM: off})
	c.life.State.Jobs.Snapshots = append(c.life.State.Jobs.Snapshots, life.Backup{Cluster: key, VM: backup})
	must(t, c, "rightsizing", map[string]string{"cluster": key}, map[string]any{"pins": map[int]string{1: "poweredOff", 2: "oldSnapshot"}})
	live := c.applied().sim.Life().Snapshot()
	if len(live.Backups) != 0 || len(live.Off) != 0 || len(c.life.State.Off) != 0 || len(c.life.State.Jobs.Snapshots) != 0 {
		t.Fatalf("Activity carried transient operations onto role VMs: %+v, %+v", live, c.life.State)
	}
	for _, h := range c.applied().sim.Life().Clusters() {
		if h.Key == key && h.Off != 1 {
			t.Errorf("VM pinned powered off is not off: %+v", h)
		}
	}
}
