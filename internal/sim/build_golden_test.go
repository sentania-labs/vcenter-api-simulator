package sim_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/simulator/vpx"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/types"
	"github.com/vmware/govmomi/vim25/xml"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// The golden files under testdata/build-golden hold one line for every
// object a build of an example scenario registers: its reference, a digest
// of every property a client reads from it, and how many recent tasks it
// listed. They were generated at v0.7.2, before the builder stopped keeping
// its creation tasks and before hosts and VMs stopped copying their config
// templates through XML, so they also list the Task objects v0.7.2 left
// behind. To regenerate after a deliberate change to what is built:
//
//	go test ./internal/sim -run TestBuildMatchesGolden -update-build-golden
var updateGolden = flag.Bool("update-build-golden", false, "rewrite testdata/build-golden from this build")

// goldenExamples are the scenarios compared: two clusters with VMs of every
// rightsizing role and old snapshots, NFS and iSCSI storage, and the
// ten-cluster example.
var goldenExamples = []string{"rightsizing", "storage", "ten-clusters"}

// builtObject is one registered object as a client reads it.
type builtObject struct {
	ref    types.ManagedObjectReference
	props  map[string]string // property name to its normalized XML
	recent int               // references in its recentTask
	note   string            // for a task: what it did and how it ended
}

// evalLicenseProperties is how many properties vcsim's evaluation license
// has before any vCenter is made.
var evalLicenseProperties = len(simulator.EvalLicense.Properties)

// buildExample builds an example scenario as the first vCenter of a process
// is built. vcsim appends the product's name and version to its one
// evaluation license, a package variable, every time a vCenter is made, so
// what a license read returns depends on what the process built before;
// the list is cut back to where it began, with no room to grow in place.
func buildExample(t *testing.T, name string) *env {
	t.Helper()
	simulator.EvalLicense.Properties = simulator.EvalLicense.Properties[:evalLicenseProperties:evalLicenseProperties]
	sc, err := scenario.Load("../../examples/scenarios/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	sc.Latency = scenario.Latency{}
	reg := registry.InMemory(sc.Seed)
	return startOptions(t, sim.Options{Topology: topology.Generate(sc, reg), Registry: reg})
}

var (
	stampRE         = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)
	scratchRE       = regexp.MustCompile(`/(vcsimulator|govcsim)-\d+`)
	changeVersionRE = regexp.MustCompile(`<changeVersion>\d+</changeVersion>`)
	recentRE        = regexp.MustCompile(`<ManagedObjectReference `)
	descriptionRE   = regexp.MustCompile(`<descriptionId>([^<]*)</descriptionId>`)
	stateRE         = regexp.MustCompile(`<state>([^<]*)</state>`)
)

// normalizer replaces the few values that differ between two builds of one
// scenario: times read from the wall clock while this test ran, the
// directories the build made for itself, the loopback addresses it and this
// test listen on, the session this test signed in with, and a
// config.changeVersion that vcsim took from the wall clock. Every other
// value is compared as it is.
//
// vcsim also reads the wall clock when its packages are initialized, for
// the default alarms, customization specs and extension: those times are as
// old as the test binary, however long it ran before this test. wallClockSince
// gives the time to normalize from, whenever the test starts.
func wallClockSince(now time.Time) time.Time {
	since := now.Add(-time.Minute)
	// vpx is initialized before the simulator package that imports it, so
	// its alarms hold the earliest of these times
	if started := vpx.Alarm[0].Info.LastModifiedTime.Add(-time.Second); started.Before(since) {
		return started
	}
	return since
}

type normalizer struct {
	since   time.Time
	tmp     string
	session string
	listen  []string
}

func (n normalizer) apply(s string) string {
	s = stampRE.ReplaceAllStringFunc(s, func(v string) string {
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil && at.After(n.since) {
			return "WALL-CLOCK"
		}
		return v
	})
	s = strings.ReplaceAll(s, n.tmp, "TMP")
	for _, u := range n.listen {
		s = strings.ReplaceAll(s, u, "LISTEN")
	}
	s = scratchRE.ReplaceAllString(s, "/$1-N")
	if n.session != "" {
		s = strings.ReplaceAll(s, n.session, "SESSION")
	}
	// vcsim stamps a config's changeVersion with the wall clock's nanoseconds
	s = changeVersionRE.ReplaceAllStringFunc(s, func(v string) string {
		if at, err := strconv.ParseInt(v[len("<changeVersion>"):len(v)-len("</changeVersion>")], 10, 64); err == nil && at > n.since.UnixNano() {
			return "<changeVersion>WALL-CLOCK</changeVersion>"
		}
		return v
	})
	return s
}

// unreadable are the simulator's own registry objects that are no managed
// object: they have no properties to read.
var unreadable = map[string]bool{"DataProviderResourceModel": true, "VcsimulatorVMRoles": true}

// readAll reads every property of every object in the registry the way a
// client does, RetrievePropertiesEx with all set over /sdk, and then the
// task history as a history collector pages it.
func readAll(t *testing.T, e *env, since time.Time) []builtObject {
	t.Helper()
	ctx := context.Background()
	norm := normalizer{since: since, tmp: os.TempDir(), listen: []string{strings.TrimSuffix(sim.InternalURL(e.sim), "/sdk"), e.srv.URL}}
	if s, err := session.NewManager(e.client).UserSession(ctx); err == nil && s != nil {
		norm.session = s.Key
	}
	refs := sim.AllReferences(e.sim)
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Type != refs[j].Type {
			return refs[i].Type < refs[j].Type
		}
		return refs[i].Value < refs[j].Value
	})
	var out []builtObject
	for _, ref := range refs {
		if unreadable[ref.Type] {
			continue
		}
		o := builtObject{ref: ref, props: map[string]string{}}
		res, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{
			This: e.client.ServiceContent.PropertyCollector,
			SpecSet: []types.PropertyFilterSpec{{
				PropSet:   []types.PropertySpec{{Type: ref.Type, All: types.NewBool(true)}},
				ObjectSet: []types.ObjectSpec{{Obj: ref}},
			}},
		})
		if err != nil {
			t.Fatalf("%v: %v", ref, err)
		}
		if res.Returnval == nil || res.Returnval.Token != "" || len(res.Returnval.Objects) != 1 {
			t.Fatalf("%v: not one whole object: %+v", ref, res.Returnval)
		}
		c := res.Returnval.Objects[0]
		for _, p := range c.PropSet {
			b, err := xml.Marshal(p)
			if err != nil {
				t.Fatalf("%v %s: %v", ref, p.Name, err)
			}
			text := norm.apply(string(b))
			if p.Name == "recentTask" {
				// compared by count: the list names the tasks themselves
				o.recent = len(recentRE.FindAllString(text, -1))
				continue
			}
			o.props[p.Name] = text
			if ref.Type == "Task" && p.Name == "info" {
				o.note = first(descriptionRE, text) + " " + first(stateRE, text)
			}
		}
		for _, m := range c.MissingSet {
			b, _ := xml.Marshal(m)
			o.props["(missing) "+m.Path] = norm.apply(string(b))
		}
		out = append(out, o)
	}
	return append(out, taskHistory(t, e, norm))
}

func first(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return "-"
}

// taskHistory is what a new task history collector over everything holds:
// its latest page at the largest page size, and what reading back from it
// returns.
func taskHistory(t *testing.T, e *env, norm normalizer) builtObject {
	t.Helper()
	ctx := context.Background()
	made, err := methods.CreateCollectorForTasks(ctx, e.client, &types.CreateCollectorForTasks{This: *e.client.ServiceContent.TaskManager})
	if err != nil {
		t.Fatal(err)
	}
	c := made.Returnval
	defer methods.DestroyCollector(ctx, e.client, &types.DestroyCollector{This: c})
	if _, err := methods.SetCollectorPageSize(ctx, e.client, &types.SetCollectorPageSize{This: c, MaxCount: 1000}); err != nil {
		t.Fatal(err)
	}
	o := builtObject{ref: types.ManagedObjectReference{Type: "(TaskHistory)", Value: "all"}, props: map[string]string{}}
	res, err := methods.RetrievePropertiesEx(ctx, e.client, &types.RetrievePropertiesEx{
		This: e.client.ServiceContent.PropertyCollector,
		SpecSet: []types.PropertyFilterSpec{{
			PropSet:   []types.PropertySpec{{Type: c.Type, PathSet: []string{"latestPage"}}},
			ObjectSet: []types.ObjectSpec{{Obj: c}},
		}},
	})
	if err != nil || res.Returnval == nil || len(res.Returnval.Objects) != 1 {
		t.Fatalf("task history latestPage: %v %+v", err, res)
	}
	for _, p := range res.Returnval.Objects[0].PropSet {
		b, _ := xml.Marshal(p)
		o.props[p.Name] = norm.apply(string(b))
	}
	if _, err := methods.RewindCollector(ctx, e.client, &types.RewindCollector{This: c}); err != nil {
		t.Fatal(err)
	}
	next, err := methods.ReadNextTasks(ctx, e.client, &types.ReadNextTasks{This: c, MaxCount: 1000})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := xml.Marshal(next)
	o.props["(ReadNextTasks)"] = norm.apply(string(b))
	return o
}

func (o builtObject) names() []string {
	var names []string
	for n := range o.props {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (o builtObject) digest() string {
	h := sha256.New()
	for _, n := range o.names() {
		fmt.Fprintf(h, "%s\x00%s\x00", n, o.props[n])
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:16])
}

func (o builtObject) key() string { return o.ref.Type + ":" + o.ref.Value }

// writeDump writes every property of every object as text under the
// directory VCSIM_BUILD_DUMP names, to diff two builds by hand when a
// digest differs.
func writeDump(t *testing.T, name string, objs []builtObject) {
	dir := os.Getenv("VCSIM_BUILD_DUMP")
	if dir == "" {
		return
	}
	var b bytes.Buffer
	for _, o := range objs {
		fmt.Fprintf(&b, "%s recentTask = %d\n", o.key(), o.recent)
		for _, n := range o.names() {
			fmt.Fprintf(&b, "%s %s = %s\n", o.key(), n, o.props[n])
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name+".txt"), b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

type goldenLine struct {
	digest string
	recent string
	note   string
}

func readGolden(t *testing.T, path string) (map[string]goldenLine, []string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := map[string]goldenLine{}
	var order []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), " ", 4)
		if len(parts) < 3 {
			t.Fatalf("%s: bad line %q", path, sc.Text())
		}
		g := goldenLine{digest: parts[1], recent: parts[2]}
		if len(parts) == 4 {
			g.note = parts[3]
		}
		lines[parts[0]] = g
		order = append(order, parts[0])
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return lines, order
}

// TestBuildMatchesGolden builds each example and compares every property of
// every object, as a client reads it, with the digest recorded at v0.7.2.
// The one difference allowed is the one the builder makes on purpose: the
// Task objects of its own creation calls, all of them finished, are gone
// when the build is, and with them the references to them in recentTask.
// The task history a history collector reads names those tasks, so it is
// empty too, where the golden build listed them.
func TestBuildMatchesGolden(t *testing.T) {
	for _, name := range goldenExamples {
		t.Run(name, func(t *testing.T) {
			since := wallClockSince(time.Now())
			e := buildExample(t, name)
			objs := readAll(t, e, since)
			writeDump(t, name, objs)
			path := filepath.Join("testdata", "build-golden", name+".txt")
			if *updateGolden {
				var b bytes.Buffer
				for _, o := range objs {
					fmt.Fprintf(&b, "%s %s %d", o.key(), o.digest(), o.recent)
					if o.note != "" {
						fmt.Fprintf(&b, " %s", o.note)
					}
					b.WriteByte('\n')
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			golden, order := readGolden(t, path)
			built := map[string]bool{}
			bad := 0
			fail := func(format string, args ...any) {
				if bad++; bad <= 20 {
					t.Errorf(format, args...)
				}
			}
			for _, o := range objs {
				built[o.key()] = true
				if o.ref.Type == "Task" {
					fail("%s: a task of the build is still registered (%s)", o.key(), o.note)
					continue
				}
				if o.ref.Type == "(TaskHistory)" {
					for _, n := range o.names() {
						if c := len(descriptionRE.FindAllString(o.props[n], -1)); c != 0 {
							fail("%s: %s lists %d tasks after the build", o.key(), n, c)
						}
					}
					continue
				}
				g, ok := golden[o.key()]
				switch {
				case !ok:
					fail("%s: built, but not in the golden file", o.key())
				case g.digest != o.digest():
					fail("%s: properties differ from the golden file (digest %s, golden %s)", o.key(), o.digest(), g.digest)
				}
				if o.recent != 0 {
					fail("%s: recentTask lists %d tasks after the build", o.key(), o.recent)
				}
			}
			tasks := 0
			for _, key := range order {
				g := golden[key]
				if strings.HasPrefix(key, "Task:") {
					tasks++
					if !strings.HasSuffix(g.note, " success") {
						t.Errorf("%s: golden task did not finish: %q", key, g.note)
					}
					continue
				}
				if !built[key] {
					fail("%s: in the golden file, but not built", key)
				}
			}
			if bad > 20 {
				t.Errorf("and %d more differences", bad-20)
			}
			t.Logf("%s: %d objects compared with the golden file, %d differences; the golden build kept %d creation tasks", name, len(objs), bad, tasks)
		})
	}
}

// The times vcsim took from the wall clock when the test binary started are
// normalized however long the binary ran before the golden test: in a full
// run under the race detector that is more than a minute.
func TestGoldenNormalizesStartupTimes(t *testing.T) {
	started := vpx.Alarm[0].Info.LastModifiedTime
	for _, late := range []time.Duration{0, 30 * time.Second, 2 * time.Minute, time.Hour} {
		norm := normalizer{since: wallClockSince(started.Add(late)), tmp: os.TempDir()}
		in := "<lastModifiedTime>" + started.Format(time.RFC3339Nano) + "</lastModifiedTime>"
		if got, want := norm.apply(in), "<lastModifiedTime>WALL-CLOCK</lastModifiedTime>"; got != want {
			t.Errorf("a test starting %v after the binary: %s, want %s", late, got, want)
		}
	}
	// a time the scenario sets, long before the binary started, is compared
	old := "<createTime>2024-03-01T08:00:00Z</createTime>"
	if got := (normalizer{since: wallClockSince(time.Now()), tmp: os.TempDir()}).apply(old); got != old {
		t.Errorf("a scenario's time was normalized: %s", got)
	}
}
