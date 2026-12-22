package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// Configuration as YAML: the whole saved configuration as one document in
// the scenario file format, a second editor for what the forms change. A
// document is checked by the scenario package's own rules, compared with
// what is served now, and applied like any other change: right away or
// later today, through the same plan, schedule and history.
//
// What the document leaves out, and why:
//   - auth and tls: passwords, password references and key files come from
//     the deployment and are never in the saved state. A document that
//     sets them is refused.
//   - nothing else. The bookkeeping that keeps numbers and ids from being
//     reused (removed, removedHosts, addedVMs, removedVMs, vmHigh and the
//     condition ids) is in it, because without it the same document would
//     build a different environment.
//
// The seed cannot be changed here: a new seed throws the identity registry
// away. Replace everything is where that happens, with its own warnings.

func init() {
	tasks["config"] = taskDef{form: formConfig, plan: planConfig}
}

// maxConfigBytes is the largest document the page takes, and the largest
// configuration any screen may save (see fitsConfig), so the page can
// always read back what it shows. The largest shipped example is a few
// kilobytes.
const maxConfigBytes = 1 << 20

// mibText is a size in MiB: "1 MiB", "1.27 MiB".
func mibText(b int64) string {
	s := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", float64(b)/(1<<20)), "0"), ".")
	return s + " MiB"
}

// overBy says a size over the cap in bytes, so one just over it does not
// read as the same size as the cap: "1,048,577 bytes, 1 byte more than".
func overBy(n int64) string {
	return fmt.Sprintf("%s bytes, %s more than", num(int(n)), plural(int(n-maxConfigBytes), "byte"))
}

// tooLarge says by how much a document is over the size the page takes.
func tooLarge(n int64) string {
	return fmt.Sprintf("The document is %s this page takes (%s, %s bytes). Make it smaller and press Validate again.", overBy(n), mibText(maxConfigBytes), num(maxConfigBytes))
}

// fitsConfig says why a configuration cannot be saved when, written as a
// document, it would be larger than the YAML page takes and larger than
// the one it replaces (so one that is already too large, from a scenario
// file, can still be made smaller); nil when it fits.
func fitsConfig(old, next *scenario.Scenario) error {
	size := func(sc *scenario.Scenario) int64 {
		b, err := scenario.Document(Strip(sc), configHeader)
		if err != nil {
			return 0
		}
		return int64(len(b))
	}
	n := size(next)
	if n <= maxConfigBytes || n <= size(old) {
		return nil
	}
	return invalid("Written out, the configuration would be %s it can be (%s). Use shorter names, paths and descriptions", overBy(n), mibText(maxConfigBytes))
}

// configHeader is the comment at the top of the document.
var configHeader = []string{
	"vCenter Simulator configuration. The console's forms and its Configuration",
	"as YAML page change this same document. It is also a scenario file: start",
	"the simulator with -scenario and this file to build the same environment.",
	"",
	"Not in it: sign-in accounts and the certificate. The deployment sets them",
	"(-username and -password, -any-login, -tls-cert and -tls-key, -tls-dir),",
	"and the Users and Security screens change them.",
	"",
	"removed, removedHosts, addedVMs, removedVMs, vmHigh and the ids of",
	"conditions keep numbers and ids from being used twice. Leave them as they are.",
}

// secretsWhere says where the settings a document may not carry are set.
var secretsWhere = map[string]string{
	"auth": "Sign-in accounts and passwords are not part of this document, so they cannot be set here. They come from the deployment (-username and -password, -any-login, or a scenario file given at start), and the Users screen changes them. Remove auth: and its lines.",
	"tls":  "The certificate is not part of this document, so it cannot be set here. It comes from the deployment (-tls-cert and -tls-key, or -tls-dir), and the Security screen changes it. Remove tls: and its lines.",
}

type configParams struct {
	YAML string `json:"yaml"`
	// Base is the fingerprint of the document the page was opened with.
	Base string `json:"base"`
}

// configDocument is the served configuration as the page shows it: with
// the defaults written out in full and without auth and tls.
func (c *Controller) configDocument() (string, error) {
	sc := Strip(c.applied().sc)
	if err := sc.Validate(); err != nil {
		return "", err
	}
	b, err := scenario.Document(sc, configHeader)
	return string(b), err
}

func docPrint(doc string) string {
	h := sha256.Sum256([]byte(doc))
	return hex.EncodeToString(h[:8])
}

func formConfig(c *Controller, _ map[string]string, _ Caller) (*Form, error) {
	doc, err := c.configDocument()
	if err != nil {
		return nil, err
	}
	return &Form{Title: "Configuration as YAML", Crumbs: [][2]string{{"Home", "/home"}},
		Intro:   "The whole configuration as one document. The forms on the other screens change this same document, so what you see here is always current. Edit it, press Validate, and apply it like any other change.",
		Values:  map[string]any{"yaml": doc, "base": docPrint(doc)},
		Mix:     true,
		Options: map[string]any{"limit": maxConfigBytes, "seed": c.applied().sc.Seed}}, nil
}

func planConfig(c *Controller, raw json.RawMessage, _ Caller) (*Plan, error) {
	var in configParams
	if err := decodeParams(raw, &in); err != nil {
		return nil, err
	}
	p := &Plan{Go: "Apply this configuration", dest: "/config", Extra: map[string]any{}}
	stop := func(probs []scenario.Problem) (*Plan, error) {
		sort.SliceStable(probs, func(i, j int) bool { return probs[i].Line < probs[j].Line })
		probs = scenario.Capped(probs)
		p.Extra["problems"] = probs
		p.bad("yaml", "%s. Nothing can be applied until %s fixed.", upper1(plural(len(probs), "problem")), map[bool]string{true: "it is", false: "they are"}[len(probs) == 1])
		p.Idle = fmt.Sprintf("Fix the %s listed under the editor, then press Validate again.", map[bool]string{true: "problem", false: plural(len(probs), "problem")}[len(probs) == 1])
		return p, nil
	}
	if n := len(in.YAML); n > maxConfigBytes {
		return stop([]scenario.Problem{{Line: 1, Msg: tooLarge(int64(n))}})
	}
	next, doc, probs := scenario.ReadDocumentRefusing([]byte(in.YAML), secretsWhere)
	if next == nil {
		return stop(probs)
	}
	next.Auth, next.TLS = scenario.Auth{}, scenario.TLS{}
	cur := c.applied()
	// taking the version out of the document does not change the release
	keepRelease(next, cur.sc.VCenter)
	if next.Seed != "" && next.Seed != cur.sc.Seed {
		line, _ := doc.Key("seed")
		probs = append(probs, scenario.Problem{Line: line, Key: "seed", Msg: fmt.Sprintf(
			"The seed is %s, and it cannot be changed here. Every id comes from the seed, so a new one throws the identity registry away and gives every cluster, host and VM a new id. To start a new environment, use Replace everything on the Clusters screen.", cur.sc.Seed)})
	}
	// the licensing manager is checked as the Licensing screen checks it
	// when it is new or changed: an id, and an https address with no user
	// or password in it. What a tool registered itself stays as it is.
	if m, was := next.Licensing.Manager, cur.sc.Licensing.Manager; m != nil && (was == nil || m.Identity != was.Identity || m.URL != was.URL) {
		if !scenario.ValidManagerIdentity(m.Identity) {
			probs = append(probs, doc.Locate(errors.New("licensing.manager.identity: must be an id in the form 00000000-0000-0000-0000-000000000000")))
		}
		if !scenario.ValidManagerURL(m.URL) {
			probs = append(probs, doc.Locate(errors.New("licensing.manager.url: must be an address that starts with https://, with a host name and no user name, password, query or fragment, for example "+exampleManagerURL)))
		}
	}
	removedToo := false
	for _, o := range next.Clusters {
		if next.IsRemoved(o.Key) {
			removedToo = true
			probs = append(probs, doc.Locate(fmt.Errorf("clusters[%s]: this cluster is listed under removed, so it cannot have settings under clusters as well. Delete this entry to remove the cluster, or take it out of removed to keep it", o.Key)))
		}
	}
	// the document's own indexes, before faults and latency become conditions
	if !removedToo {
		if err := clone(next).Validate(); err != nil {
			probs = append(probs, doc.Locate(err))
		} else if err := next.CheckServedArchitecture(); err != nil {
			problem := doc.Locate(err)
			problem.Msg = scenario.ErrNoVSANSupport.Error()
			probs = append(probs, problem)
		}
	}
	if len(probs) > 0 {
		return stop(probs)
	}
	// as at start: a file's faults, latency and statsPrimary: false become
	// conditions, with ids that follow the ones used so far
	seq := c.seq
	c.lift(next)
	lifted := c.seq
	c.seq = seq
	if err := next.Validate(); err != nil {
		return stop([]scenario.Problem{doc.Locate(err)})
	}
	topo := topology.Generate(clone(next), c.reg.Clone())
	if err := validateHostVersionTargets(next, topo); err != nil {
		return stop([]scenario.Problem{doc.Locate(err)})
	}
	p.Extra["valid"] = true
	was := Strip(cur.sc)
	_ = was.Validate()
	if configJSON(was) == configJSON(Strip(next)) {
		p.Idle = "The document is valid and the same as the current configuration. Nothing would change."
		return p, nil
	}

	// both sides built the same way: the running vCenter may already hold
	// VMs Activity added since it was built
	before := topology.Generate(was, c.reg.Clone())
	d := c.compare(cur.sc, before, next, topo)
	if in.Base != "" {
		if now, err := c.configDocument(); err == nil && docPrint(now) != in.Base {
			p.Extra["stale"] = true
			p.Sum = append(p.Sum, note("The configuration was changed on another screen after this page was opened. This list compares the document with the configuration as it is now."))
		}
	}
	p.Sum = append(p.Sum, d.danger...)
	p.Sum = append(p.Sum, d.rebuild...)
	p.Sum = append(p.Sum, d.items...)
	rebuilt := topologyForm(cur.sc) != topologyForm(next)
	if rebuilt {
		p.Sum = append(p.Sum, say("Tools that are signed in are signed out and sign in again by themselves."),
			note("Clusters, hosts and VMs that stay keep their ids."))
	} else {
		p.Sum = append(p.Sum, note("Tools stay signed in. They see the change the next time they ask."))
	}
	p.Sum = append(p.Sum, note("Anything not listed stays as it is."))
	p.Extra["danger"] = len(d.danger)
	p.Extra["rebuild"] = len(d.rebuild)
	p.Extra["signOut"] = rebuilt
	n := len(d.danger) + len(d.rebuild) + len(d.items)
	what := plural(n, "change")
	if len(d.gone) > 0 {
		what += ", inventory removed"
		p.Go = "Apply and remove…"
		body := []string{"Applying this document deletes things a monitoring tool can see:"}
		for _, it := range d.danger {
			body = append(body, "• "+it.T)
		}
		p.Confirm = &Confirm{Title: "Remove inventory?", OK: "Remove and apply", Body: body}
	}
	p.text = "Apply a new configuration: " + what
	p.gone = d.gone
	p.apply = func() (*Outcome, error) {
		c.seq = max(c.seq, lifted)
		signedOut, err := c.applyScenario(next, false)
		if err != nil {
			return nil, err
		}
		out := &Outcome{Done: fmt.Sprintf("Applied a new configuration: %s. It is in the changes list on Home.", what),
			history: fmt.Sprintf("Applied a new configuration from the YAML page: %s.", what)}
		if signedOut {
			out.Done = fmt.Sprintf("Applied a new configuration: %s. Tools that were signed in were signed out and sign in again by themselves.", what)
		}
		return out, nil
	}
	return p, nil
}

// configJSON is a scenario in a form that compares: two documents that
// build the same environment give the same string.
func configJSON(sc *scenario.Scenario) string {
	b, _ := json.Marshal(sc)
	return string(b)
}

// configDiff is what applying a document would do, in the console's
// sentences: what is removed (asks first), what is made again with new ids,
// and everything else.
type configDiff struct {
	danger, rebuild, items []Item
	gone                   []string // the ids of what is removed, see removals
}

func (c *Controller) compare(old *scenario.Scenario, oldTopo *topology.Topology, sc *scenario.Scenario, topo *topology.Topology) configDiff {
	var d configDiff
	label := func(s *scenario.Scenario, key string) string { return clusterLabel(s, key) }
	if a, b := oldTopo.VCenterVersion, topo.VCenterVersion; a.Version != b.Version || a.Build != b.Build {
		d.items = append(d.items, say("**vCenter** reports version %s, now %s.", scenario.VersionLabel(b), scenario.VersionLabel(a)))
	}

	was := map[string]*topology.Cluster{}
	for _, cl := range oldTopo.Clusters() {
		was[cl.Key] = cl
	}
	now := map[string]*topology.Cluster{}
	for _, cl := range topo.Clusters() {
		now[cl.Key] = cl
	}
	d.gone, d.danger = removals(old, oldTopo, topo)
	for _, cl := range topo.Clusters() {
		o := was[cl.Key]
		if o == nil {
			d.items = append(d.items, say("**%s is added**, with %s and %s on %s.", label(sc, cl.Key), plural(len(cl.Hosts), "host"), plural(len(cl.VMs), "VM"), vsanName(cl.Spec.Architecture)))
			continue
		}
		name := label(sc, cl.Key)
		if o.Spec.Architecture != cl.Spec.Architecture {
			d.items = append(d.items, say("**%s becomes %s** (now %s).", name, vsanName(cl.Spec.Architecture), vsanName(o.Spec.Architecture)))
		}
		gone, added, renewed := 0, 0, []string{}
		if o.VsanUUID != cl.VsanUUID || o.Serial != cl.Serial {
			renewed = append(renewed, "the cluster")
		}
		oh := map[string]*topology.Host{}
		for _, h := range o.Hosts {
			oh[h.Key] = h
		}
		nh := map[string]*topology.Host{}
		for _, h := range cl.Hosts {
			nh[h.Key] = h
		}
		versions := map[string]int{}
		hostIDs := 0
		for _, h := range cl.Hosts {
			p := oh[h.Key]
			if p == nil {
				added++
				continue
			}
			if p.Serial != h.Serial || p.NodeUUID != h.NodeUUID || p.HardwareUUID != h.HardwareUUID {
				hostIDs++
			}
			if p.Version.Version != h.Version.Version || p.Version.Build != h.Version.Build {
				versions[scenario.VersionLabel(h.Version)]++
			}
		}
		if hostIDs > 0 {
			renewed = append(renewed, plural(hostIDs, "host"))
		}
		if added > 0 {
			d.items = append(d.items, say("**%s gets %s**%s.", name, plural(added, "new host"), fromTo(len(o.Hosts), len(cl.Hosts))))
		}
		var vs []string
		for v := range versions {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		for _, v := range vs {
			d.items = append(d.items, say("**%s:** %s change to ESX %s.", name, plural(versions[v], "host"), v))
		}
		ov := map[string]*topology.VM{}
		for _, vm := range o.VMs {
			ov[vm.Key] = vm
		}
		nv := map[string]bool{}
		roles, vmIDs := 0, 0
		for _, vm := range cl.VMs {
			nv[vm.Key] = true
			p := ov[vm.Key]
			if p == nil {
				continue
			}
			if p.Serial != vm.Serial || p.UUID != vm.UUID || p.InstanceUUID != vm.InstanceUUID {
				vmIDs++
			}
			if p.Role != vm.Role {
				roles++
			}
		}
		for _, vm := range o.VMs {
			if !nv[vm.Key] {
				gone++
			}
		}
		if vmIDs > 0 {
			renewed = append(renewed, plural(vmIDs, "VM"))
		}
		if n := len(cl.VMs) - (len(o.VMs) - gone); n > 0 {
			d.items = append(d.items, say("**%s gets %s**%s.", name, plural(n, "new VM"), fromTo(len(o.VMs), len(cl.VMs))))
		}
		if roles > 0 {
			d.items = append(d.items, say("**%s:** %s change rightsizing role.", name, plural(roles, "VM")))
		}
		if len(renewed) > 0 {
			d.rebuild = append(d.rebuild, say("**%s is rebuilt:** %s %s made again with new ids. A tool sees the old ones deleted and new ones added.", name, listAnd(renewed), map[bool]string{true: "is", false: "are"}[len(renewed) == 1 && renewed[0] == "the cluster"]))
		}
	}

	// shared datastores, by the identity the registry gives them (see
	// inventoryOf): one that moves, such as a LUN to another cluster, is
	// one removed (said above) and one added
	was2, ns := inventoryOf(oldTopo), inventoryOf(topo)
	for _, id := range sortedKeys(ns) {
		o := ns[id]
		if _, ok := was2[id]; ok || (o.kind != "nfs" && o.kind != "lun") {
			continue
		}
		where := ""
		if len(sc.Datacenters) > 1 {
			where = " in " + o.dc
		}
		d.items = append(d.items, say("**The datastore %s%s is added.**", o.name, where))
	}

	d.items = append(d.items, c.conditionChanges(old, sc)...)
	d.items = append(d.items, settingChanges(old, sc)...)
	return d
}

func shortNames(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i], _, _ = strings.Cut(n, ".")
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// conditionChanges says which slowness and faults go on, off or change,
// matched by id.
func (c *Controller) conditionChanges(old, next *scenario.Scenario) []Item {
	was := map[int]scenario.Condition{}
	for _, cond := range old.Conditions {
		was[cond.ID] = cond
	}
	var on, off, changed []string
	seen := map[int]bool{}
	for _, cond := range next.Conditions {
		seen[cond.ID] = true
		p, ok := was[cond.ID]
		if !ok {
			on = append(on, c.condText(next, cond))
			continue
		}
		a, _ := json.Marshal(p)
		b, _ := json.Marshal(cond)
		if string(a) != string(b) {
			changed = append(changed, c.condText(next, cond))
		}
	}
	for _, cond := range old.Conditions {
		if !seen[cond.ID] {
			off = append(off, c.condText(old, cond))
		}
	}
	var out []Item
	for _, t := range on {
		out = append(out, say("**Switched on:** %s", t))
	}
	for _, t := range changed {
		out = append(out, say("**Changed:** %s", t))
	}
	for _, t := range off {
		out = append(out, say("**Switched off:** %s", t))
	}
	return out
}

// settingChanges lists every other setting that differs, by where it is:
// the defaults, one cluster, a datastore, licensing. Inventory and versions
// are said above in their own words, so their settings are not repeated.
func settingChanges(old, next *scenario.Scenario) []Item {
	label := func(key string) string { return clusterLabel(next, key) }
	a, b := flatten(Strip(old)), flatten(Strip(next))
	covered := func(path string) bool {
		head, rest, _ := strings.Cut(path, ".")
		switch {
		case head == "conditions" || strings.HasPrefix(head, "conditions["), head == "removed", head == "seed",
			head == "vcenterVersion", head == "esxVersion", head == "hostVersions":
			return true
		case strings.HasPrefix(head, "datacenters[") && rest == "clusters":
			return true
		case strings.HasPrefix(head, "clusters["):
			field, _, _ := strings.Cut(rest, ".")
			switch field {
			case "esxVersion", "removedHosts", "addedVMs", "removedVMs", "hosts", "architecture", "key":
				return true
			}
			return rest == "vms.perHost"
		}
		return false
	}
	// a datastore that comes or goes is said above, not field by field
	store := func(path string) string {
		head, rest, _ := strings.Cut(path, ".")
		sub, _, _ := strings.Cut(rest, ".")
		if strings.HasPrefix(head, "datacenters[") && (strings.HasPrefix(sub, "nfs[") || strings.HasPrefix(sub, "iscsi[")) {
			return head + "." + sub
		}
		return ""
	}
	has := func(m map[string]string) map[string]bool {
		out := map[string]bool{}
		for k := range m {
			if s := store(k); s != "" {
				out[s] = true
			}
		}
		return out
	}
	inA, inB := has(a), has(b)
	type change struct{ path, from, to string }
	groups := map[string][]change{}
	var order []string
	add := func(path, from, to string) {
		if covered(path) {
			return
		}
		if st := store(path); st != "" && !(inA[st] && inB[st]) {
			return
		}
		g, rest := area(path, label)
		if g == "" {
			return
		}
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], change{rest, from, to})
	}
	for _, k := range sortedKeys(a) {
		if v, ok := b[k]; !ok {
			add(k, a[k], "")
		} else if v != a[k] {
			add(k, a[k], v)
		}
	}
	for _, k := range sortedKeys(b) {
		if _, ok := a[k]; !ok {
			add(k, "", b[k])
		}
	}
	var out []Item
	if a, b := old.DNSDomain(), next.DNSDomain(); a != b {
		out = append(out, say("**The DNS domain** changes from %s to %s: host names, the hosts' own DNS and VM guest host names follow it. Hosts and VMs keep their ids.", a, b))
	}
	for _, g := range order {
		cs := groups[g]
		var parts []string
		for i, ch := range cs {
			if i == 4 {
				parts = append(parts, fmt.Sprintf("and %d more", len(cs)-4))
				break
			}
			switch {
			case ch.from == "":
				parts = append(parts, fmt.Sprintf("%s set to %s", ch.path, ch.to))
			case ch.to == "":
				parts = append(parts, fmt.Sprintf("%s no longer set (was %s)", ch.path, ch.from))
			default:
				parts = append(parts, fmt.Sprintf("%s %s to %s", ch.path, ch.from, ch.to))
			}
		}
		out = append(out, say("%s: %s.", g, strings.Join(parts, "; ")))
	}
	return out
}

// area names the part of the configuration a setting belongs to, as the
// bold start of a sentence, and the rest of its path.
func area(path string, label func(string) string) (string, string) {
	head, rest, _ := strings.Cut(path, ".")
	name := head
	if i := strings.IndexByte(head, '['); i >= 0 {
		name = head[:i]
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(head, name+"["), "]")
	switch name {
	case "defaults":
		return "**The defaults for every cluster** change", rest
	case "clusters":
		if rest == "" {
			return "", ""
		}
		return fmt.Sprintf("**%s** changes", label(inner)), rest
	case "vary":
		return "**How clusters vary** changes", rest
	case "licensing":
		return "**Licensing** changes", rest
	case "domain":
		return "", "" // said in its own words
	case "telemetrySeed":
		return "**The telemetry seed** changes (every metric value changes, no id does)", "telemetrySeed"
	case "forceNewerHosts":
		return "**Hosts newer than vCenter**", "forceNewerHosts"
	case "datacenters":
		if rest == "" {
			return fmt.Sprintf("**The datacenter %s** changes", inner), head
		}
		sub, more, _ := strings.Cut(rest, ".")
		if strings.HasPrefix(sub, "nfs[") || strings.HasPrefix(sub, "iscsi[") {
			kind, id, _ := strings.Cut(strings.TrimSuffix(sub, "]"), "[")
			if more == "" {
				return "", "" // the datastore comes or goes: said above
			}
			if kind == "nfs" {
				return fmt.Sprintf("**The NFS datastore %s** changes", id), more
			}
			return fmt.Sprintf("**The iSCSI storage of %s** changes", label(id)), more
		}
		return fmt.Sprintf("**The datacenter %s** changes", inner), rest
	}
	return "**Other settings** change", path
}

// flatten is every setting of a scenario as path = value, lists of things
// keyed by their key, name or cluster, lists of numbers and words as one
// value.
func flatten(sc *scenario.Scenario) map[string]string {
	b, _ := json.Marshal(sc)
	var v any
	_ = json.Unmarshal(b, &v)
	out := map[string]string{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if len(x) == 0 && heldEmpty(path) {
				out[path] = "{}"
			}
			for k, y := range x {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, y)
			}
		case []any:
			objects := len(x) > 0
			for _, y := range x {
				if _, ok := y.(map[string]any); !ok {
					objects = false
				}
			}
			if !objects {
				var parts []string
				for _, y := range x {
					parts = append(parts, fmt.Sprint(y))
				}
				out[path] = "[" + strings.Join(parts, ", ") + "]"
				return
			}
			for i, y := range x {
				m := y.(map[string]any)
				id := fmt.Sprint(i + 1)
				for _, k := range []string{"key", "name", "cluster"} {
					if s, ok := m[k].(string); ok && s != "" {
						id = s
						break
					}
				}
				walk(fmt.Sprintf("%s[%s]", path, id), y)
			}
		case float64:
			out[path] = strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%f", x), "0"), ".")
		default:
			out[path] = fmt.Sprint(x)
		}
	}
	walk("", v)
	return out
}

// heldEmpty says whether an empty group at path is set on purpose: a
// pointer to one, or an entry of a map (see scenario.Document).
func heldEmpty(path string) bool {
	parent, last := "", path
	if i := strings.LastIndexByte(path, '.'); i >= 0 {
		parent, last = path[:i], path[i+1:]
	}
	switch last {
	case "rightsizing", "vmsPerHost", "domWorlds", "snapshotAgeDays", "perfQuery", "sdk":
		return true
	}
	return strings.HasSuffix(parent, "hostVersions") || strings.HasSuffix(parent, "families")
}
