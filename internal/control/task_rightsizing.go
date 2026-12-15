package control

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

func init() {
	tasks["rightsizing"] = taskDef{form: formRightsizing, plan: planRightsizing}
}

type rightsizingView struct {
	Follow bool                  `json:"follow"`
	Shares *scenario.Rightsizing `json:"shares"`
	Age    scenario.Range        `json:"age"`
	Counts map[string]int        `json:"counts"`
	Pins   []rightsizingVM       `json:"pins"`
}

type rightsizingVM struct {
	Number int    `json:"number"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Pin    string `json:"pin,omitempty"`
}

func followsRightsizing(sc *scenario.Scenario, key string) bool {
	spec, _ := sc.Override(key)
	return spec.VMs.Rightsizing == nil
}

func hasRightsizingFollowers(sc *scenario.Scenario) bool {
	own := make(map[string]bool, len(sc.Clusters))
	for _, cl := range sc.Clusters {
		own[cl.Key] = cl.VMs.Rightsizing != nil
	}
	for _, key := range sc.ClusterKeys() {
		if !own[key] {
			return true
		}
	}
	return false
}

func roleKey(role string) string {
	if role == "" {
		return scenario.RoleNormal
	}
	return role
}

func rightsizingCounts(cl *topology.Cluster) map[string]int {
	counts := make(map[string]int)
	for _, vm := range cl.LiveVMs() {
		counts[roleKey(vm.Role)]++
	}
	return counts
}

func rightsizingVMs(cl *topology.Cluster, pinsOnly bool) []rightsizingVM {
	rows := []rightsizingVM{}
	if !pinsOnly {
		for _, vm := range cl.LiveVMs() {
			rows = append(rows, rightsizingVM{Number: vm.Index + 1, Name: vm.Name, Role: roleKey(vm.Role)})
		}
		return rows
	}
	live := make(map[int]string, len(cl.VMRoles))
	for _, vm := range cl.LiveVMs() {
		n := vm.Index + 1
		if _, pinned := cl.VMRoles[n]; pinned {
			live[n] = roleKey(vm.Role)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(cl.VMRoles)) {
		rows = append(rows, rightsizingVM{Number: n, Name: fmt.Sprintf("%s-vm-%03d", cl.Name, n), Role: live[n], Pin: cl.VMRoles[n]})
	}
	return rows
}

type rightsizingFields struct {
	Idle, PoweredOff, Oversized, Undersized, OldSnapshots, Min, Max N
}

type rightsizingParams struct {
	rightsizingFields
	Cluster string         `json:"cluster"`
	Follow  bool           `json:"follow"`
	Pins    map[int]string `json:"pins"`
}

func rightsizingValues(rs *scenario.Rightsizing) map[string]any {
	age := rs.SnapshotAge()
	return map[string]any{
		"idle": rs.Share(scenario.RoleIdle), "poweredOff": rs.Share(scenario.RolePoweredOff),
		"oversized": rs.Share(scenario.RoleOversized), "undersized": rs.Share(scenario.RoleUndersized),
		"oldSnapshots": rs.Share(scenario.RoleOldSnapshot), "min": age.Min, "max": age.Max,
	}
}

func formRightsizing(c *Controller, q map[string]string, _ Caller) (*Form, error) {
	r := c.applied()
	def := r.sc.Defaults.VMs.Rightsizing
	f := &Form{Crumbs: [][2]string{{"Clusters", "/clusters"}}, Options: map[string]any{"defaults": rightsizingValues(def)}}
	if key := q["cluster"]; key != "" {
		cl := c.findCluster(key)
		if cl == nil {
			return nil, noCluster(key)
		}
		f.Title = "Rightsizing for " + cl.Name
		f.Intro = fmt.Sprintf("In %s, %s. Which share of them idles, stays powered off, is oversized or undersized, or carries an old snapshot: the things capacity tools such as VCF Operations look for.", cl.Datacenter.Name, plural(len(cl.LiveVMs()), "VM"))
		f.Crumbs = append(f.Crumbs, [2]string{cl.Name, "/cluster/" + key})
		f.Values = rightsizingValues(cl.Spec.VMs.Rightsizing)
		f.Values["cluster"] = key
		f.Values["follow"] = followsRightsizing(r.sc, key)
		f.Values["pins"] = maps.Clone(cl.VMRoles)
		f.Options["vms"] = rightsizingVMs(cl, false)
		f.Options["pins"] = rightsizingVMs(cl, true)
		f.Options["counts"] = rightsizingCounts(cl)
		f.Options["name"] = cl.Name
		return f, nil
	}
	f.Title = "Rightsizing defaults"
	f.Values = rightsizingValues(def)
	following := []string{}
	counts := map[string]int{}
	vms := 0
	for _, cl := range r.topo.Clusters() {
		if followsRightsizing(r.sc, cl.Key) {
			following = append(following, cl.Name+" in "+cl.Datacenter.Name)
			for role, count := range rightsizingCounts(cl) {
				counts[role] += count
			}
			vms += len(cl.LiveVMs())
		}
	}
	which := "No cluster follows them now."
	if len(following) > 0 {
		verb := "follow"
		if len(following) == 1 {
			verb = "follows"
		}
		which = listAnd(following) + " " + verb + " them now."
	}
	f.Intro = "The shares every cluster uses until it is given its own. " + which
	f.Options["following"] = len(following)
	f.Options["counts"] = counts
	f.Options["vmCount"] = vms
	return f, nil
}

func (in rightsizingFields) settings(p *Plan) *scenario.Rightsizing {
	total := 0
	sharesOK := true
	for _, field := range []struct {
		key string
		in  N
	}{
		{"idle", in.Idle}, {"poweredOff", in.PoweredOff}, {"oversized", in.Oversized},
		{"undersized", in.Undersized}, {"oldSnapshots", in.OldSnapshots},
	} {
		switch {
		case !field.in.OK:
			p.bad(field.key, "Type a whole number from 0 to 100.")
		case field.in.V < 0:
			p.bad(field.key, "A share cannot be below 0%%.")
		case field.in.V > 100:
			p.bad(field.key, "At most 100%%.")
		default:
			total += field.in.V
			continue
		}
		sharesOK = false
	}
	if sharesOK && total > 100 {
		p.bad("total", "The shares add up to %d%%. Together they can be 100%% at most, so take %d off one or more.", total, total-100)
	}
	for _, field := range []struct {
		key string
		in  N
	}{{"min", in.Min}, {"max", in.Max}} {
		if !field.in.OK {
			p.bad(field.key, "Type a whole number of days from 1 to 3,650.")
		} else if !field.in.in(1, 3650) {
			p.bad(field.key, "From 1 to 3,650 days.")
		}
	}
	if p.Errors["min"] == "" && p.Errors["max"] == "" && in.Min.V > in.Max.V {
		p.bad("min", "The youngest is older than the oldest. Make it %s days or less, or raise the oldest.", num(in.Max.V))
	}
	var empty *scenario.Rightsizing
	age := scenario.Range{Min: in.Min.V, Max: in.Max.V}
	if len(p.Errors) == 0 && total == 0 && age == empty.SnapshotAge() {
		return nil
	}
	return &scenario.Rightsizing{
		Idle: in.Idle.V, PoweredOff: in.PoweredOff.V, Oversized: in.Oversized.V, Undersized: in.Undersized.V,
		OldSnapshots: in.OldSnapshots.V, SnapshotAgeDays: &age,
	}
}

func planRightsizing(c *Controller, raw json.RawMessage, _ Caller) (*Plan, error) {
	var in rightsizingParams
	if err := decodeParams(raw, &in); err != nil {
		return nil, err
	}
	r := c.applied()
	def := r.sc.Defaults.VMs.Rightsizing
	p := &Plan{Go: "Save the defaults", dest: "/clusters", text: "Change the rightsizing defaults"}
	var cl *topology.Cluster
	if in.Cluster != "" {
		cl = c.findCluster(in.Cluster)
		if cl == nil {
			return nil, noCluster(in.Cluster)
		}
		p.Go, p.dest = "Save rightsizing", "/cluster/"+in.Cluster
		p.text = "Change rightsizing for " + clusterLabel(r.sc, in.Cluster)
	} else if in.Follow || len(in.Pins) > 0 {
		p.bad("_", "Only a cluster can follow the defaults or pin VMs.")
	}

	rs := def
	if !in.Follow {
		rs = in.settings(p)
		if len(p.Errors) == 0 {
			if err := rs.Validate("rightsizing"); err != nil {
				p.bad("_", "%s", err)
			}
		}
		if cl != nil && rs == nil {
			// A missing override follows the defaults. An empty group gives
			// this cluster zero shares even when the defaults are nonzero.
			rs = &scenario.Rightsizing{}
		}
	}
	if cl != nil && len(in.Pins) > 0 {
		live := make(map[int]bool, len(cl.LiveVMs()))
		for _, vm := range cl.LiveVMs() {
			live[vm.Index+1] = true
		}
		for _, n := range slices.Sorted(maps.Keys(in.Pins)) {
			if !live[n] {
				p.bad("pins", "VM %d no longer exists in this cluster. Remove its pin to save.", n)
			} else if !scenario.ValidRole(in.Pins[n]) {
				p.bad("pins", "Choose a valid role for VM %d.", n)
			}
		}
	}
	if len(p.Errors) > 0 {
		p.Idle = "Fix what is marked in red and this box will say what happens."
		// Only the shares and pins affect the count. The edit form can still
		// show it while a value is being corrected, as the plan remains invalid.
		if !in.Follow {
			rs = &scenario.Rightsizing{
				Idle: previewShare(in.Idle), PoweredOff: previewShare(in.PoweredOff),
				Oversized: previewShare(in.Oversized), Undersized: previewShare(in.Undersized),
				OldSnapshots: previewShare(in.OldSnapshots),
			}
		}
		counts := map[string]int{}
		if cl != nil {
			counts, _ = previewRoles(cl, rs, in.Pins)
		} else {
			for _, follower := range r.topo.Clusters() {
				if followsRightsizing(r.sc, follower.Key) {
					n, _ := previewRoles(follower, rs, follower.VMRoles)
					addRoleCounts(counts, n)
				}
			}
		}
		p.Extra = map[string]any{"counts": counts}
		return p, nil
	}

	counts := map[string]int{}
	p.Extra = map[string]any{"counts": counts}
	if cl == nil {
		planRightsizingDefaults(p, r, rs, counts)
	} else {
		planClusterRightsizing(p, r.sc, cl, in, rs, counts)
	}
	if p.Idle != "" {
		p.Extra["unchanged"] = true
		return p, nil
	}
	if cl != nil || hasRightsizingFollowers(r.sc) {
		p.Sum = append(p.Sum, note("Connected tools will need to sign in again. VMs keep their identities."))
	}
	p.apply = func() (*Outcome, error) {
		next := clone(r.sc)
		done := "Changed the rightsizing defaults."
		mark := Mark{Type: "rightsizing", ID: "defaults", Tag: "Just changed"}
		if cl == nil {
			next.Defaults.VMs.Rightsizing = rs
		} else {
			o := override(next, cl.Key)
			switch {
			case in.Follow:
				o.VMs.Rightsizing = nil
			case !sameRightsizing(cl.Spec.VMs.Rightsizing, rs) || followsRightsizing(r.sc, cl.Key):
				o.VMs.Rightsizing = rs
			}
			o.VMRoles = in.Pins
			source := "its own shares"
			if in.Follow {
				source = "follows the defaults"
			}
			total := len(cl.LiveVMs())
			done = fmt.Sprintf("Changed rightsizing for %s: %s, %s of %s VMs have a role.", clusterLabel(r.sc, cl.Key), source, num(total-counts[scenario.RoleNormal]), num(total))
			mark.ID = cl.Key
		}
		if _, err := c.applyScenario(next, false); err != nil {
			return nil, err
		}
		return &Outcome{Done: done + " It is in the changes list on Home.", history: done, Marks: []Mark{mark}}, nil
	}
	return p, nil
}

func previewShare(n N) int {
	if n.in(0, 100) {
		return n.V
	}
	return 0
}

func addRoleCounts(total, more map[string]int) {
	for role, count := range more {
		total[role] += count
	}
}

func sameRightsizing(a, b *scenario.Rightsizing) bool {
	if a.SnapshotAge() != b.SnapshotAge() {
		return false
	}
	for _, role := range scenario.Roles {
		if a.Share(role) != b.Share(role) {
			return false
		}
	}
	return true
}

func previewRoles(cl *topology.Cluster, rs *scenario.Rightsizing, pins map[int]string) (map[string]int, int) {
	counts, moved := map[string]int{}, 0
	for _, vm := range cl.LiveVMs() {
		role := topology.RoleForVM(vm, rs, pins)
		counts[roleKey(role)]++
		if vm.Role != role {
			moved++
		}
	}
	return counts, moved
}

func planRightsizingDefaults(p *Plan, r *running, rs *scenario.Rightsizing, counts map[string]int) {
	cur := r.sc.Defaults.VMs.Rightsizing
	changed := !sameRightsizing(cur, rs) || (cur != nil && rs == nil)
	own := []string{}
	for _, cl := range r.topo.Clusters() {
		label := bold(cl.Name + " in " + cl.Datacenter.Name)
		if !followsRightsizing(r.sc, cl.Key) {
			own = append(own, label)
			continue
		}
		n, moved := previewRoles(cl, rs, cl.VMRoles)
		addRoleCounts(counts, n)
		if changed {
			if moved == 0 {
				p.Sum = append(p.Sum, say("%s: no VM changes role.", label))
			} else {
				total := len(cl.LiveVMs())
				p.Sum = append(p.Sum, say("%s: %s %s role; %s of %s will have one.", label, plural(moved, "VM"), changeVerb(moved), num(total-n[scenario.RoleNormal]), num(total)))
			}
		}
	}
	if !changed {
		p.Idle = "Nothing has changed yet. Change a share or the snapshot age and this box will say what happens."
		return
	}
	if len(p.Sum) == 0 {
		p.Sum = append(p.Sum, say("No cluster follows the defaults, so no VM changes now. A cluster you set to follow the defaults later gets these."))
	}
	if age, was := rs.SnapshotAge(), cur.SnapshotAge(); age != was {
		p.Sum = append(p.Sum, say("**Old snapshots** are dated %s to %s days back, now %s to %s.", num(age.Min), num(age.Max), num(was.Min), num(was.Max)))
	}
	if len(own) == 1 {
		p.Sum = append(p.Sum, note("%s has its own shares and does not change.", own[0]))
	} else if len(own) > 1 {
		p.Sum = append(p.Sum, note("%s have their own shares and do not change.", listAnd(own)))
	}
}

func planClusterRightsizing(p *Plan, sc *scenario.Scenario, cl *topology.Cluster, in rightsizingParams, rs *scenario.Rightsizing, counts map[string]int) {
	cur := cl.Spec.VMs.Rightsizing
	after, moved := previewRoles(cl, rs, in.Pins)
	maps.Copy(counts, after)
	followChanged := in.Follow != followsRightsizing(sc, cl.Key)
	pinsChanged := !maps.Equal(in.Pins, cl.VMRoles)
	if !followChanged && !pinsChanged && sameRightsizing(cur, rs) {
		p.Idle = "Nothing has changed yet. Change a share, the snapshot age or a pin and this box will say what happens."
		return
	}
	if followChanged {
		if in.Follow {
			p.Sum = append(p.Sum, say("**%s follows the defaults again**, so its shares and snapshot age come from the Clusters screen.", cl.Name))
		} else {
			p.Sum = append(p.Sum, say("**%s gets its own shares**, so later changes to the defaults no longer reach it.", cl.Name))
		}
	}
	before := rightsizingCounts(cl)
	for _, role := range scenario.Roles {
		if after[role] != before[role] {
			p.Sum = append(p.Sum, say("**%s:** %s, now %s.", rightsizingRoleNames[role], plural(after[role], "VM"), num(before[role])))
		} else if rs.Share(role) != cur.Share(role) {
			p.Sum = append(p.Sum, say("**%s:** %d%%, now %d%%. The count stays at %s.", rightsizingRoleNames[role], rs.Share(role), cur.Share(role), plural(after[role], "VM")))
		}
	}
	if moved > 0 {
		p.Sum = append(p.Sum, say("%s %s role. One that loses a role carries a normal load again; one that gains a role behaves that way from the next sample.", plural(moved, "VM"), changeVerb(moved)))
	}
	if age, was := rs.SnapshotAge(), cur.SnapshotAge(); age != was {
		p.Sum = append(p.Sum, say("**Old snapshots** are dated %s to %s days back, now %s to %s. Each VM with that role gets its snapshot replaced by one of the new age.", num(age.Min), num(age.Max), num(was.Min), num(was.Max)))
	}
	for _, n := range slices.Sorted(maps.Keys(in.Pins)) {
		if role := in.Pins[n]; role != cl.VMRoles[n] {
			name := lowerWord(rightsizingRoleNames[role])
			if role == scenario.RoleOldSnapshot {
				name = "old snapshot"
			}
			p.Sum = append(p.Sum, say("**%s-vm-%03d** is pinned to %s.", cl.Name, n, name))
		}
	}
	for _, n := range slices.Sorted(maps.Keys(cl.VMRoles)) {
		if _, kept := in.Pins[n]; !kept {
			p.Sum = append(p.Sum, say("The pin on **%s-vm-%03d** is removed; it takes the role the shares give it.", cl.Name, n))
		}
	}
	normal := after[scenario.RoleNormal]
	if normal == 0 {
		p.Sum = append(p.Sum, note("No VM in %s is left without a role, so Activity will not power off or back up any VM here.", cl.Name))
	} else {
		p.Sum = append(p.Sum, note("%s without a role. Activity can power those off and back them up.", plural(normal, "VM")))
	}
}

var rightsizingRoleNames = map[string]string{
	scenario.RoleIdle: "Idle", scenario.RolePoweredOff: "Powered off", scenario.RoleOversized: "Oversized",
	scenario.RoleUndersized: "Undersized", scenario.RoleOldSnapshot: "Old snapshots", scenario.RoleNormal: "No role",
}

func changeVerb(n int) string {
	if n == 1 {
		return "changes"
	}
	return "change"
}
