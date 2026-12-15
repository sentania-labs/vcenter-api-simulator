package scenario

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jsonOf(t *testing.T, s *Scenario) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Every shipped example, written as a document and read back, is the same
// scenario, and the document is itself a valid scenario file.
func TestDocumentRoundTrip(t *testing.T) {
	files, _ := filepath.Glob("../../examples/scenarios/*.yaml")
	for _, f := range files {
		s, err := Load(f)
		if err != nil {
			t.Fatal(err)
		}
		s.Auth, s.TLS = Auth{}, TLS{}
		from := time.Date(2026, 12, 14, 15, 5, 0, 0, time.UTC)
		cond := Condition{ID: 9, Kind: CondPerfDown, From: &from}
		if s.noVSANArchitectureSetting() != "" {
			cond.Kind, cond.Which, cond.FixedMs = CondSlow, WhichInv, 10
		}
		s.Conditions = append(s.Conditions, cond)
		s.Clusters = append(s.Clusters, ClusterOverride{Key: s.ClusterKeys()[0], VMRoles: map[int]string{1: RoleIdle, 2: RoleNormal}})
		if err := s.Validate(); err != nil {
			// two overrides of one cluster in the examples that have one
			s.Clusters = s.Clusters[:len(s.Clusters)-1]
			if err := s.Validate(); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
		}
		doc, err := Document(s, []string{"a note"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(doc), "# a note\n") {
			t.Errorf("%s: no header:\n%s", f, doc)
		}
		back, d, probs := ReadDocument(doc)
		if len(probs) > 0 || d == nil {
			t.Fatalf("%s: %v\n%s", f, probs, doc)
		}
		if err := back.Validate(); err != nil {
			t.Fatalf("%s: %v\n%s", f, err, doc)
		}
		if a, b := jsonOf(t, s), jsonOf(t, back); a != b {
			t.Errorf("%s: not the same after a round trip:\n%s\n%s\n%s", f, a, b, doc)
		}
		if _, err := Parse(doc); err != nil {
			t.Errorf("%s: the document is not a scenario file: %v", f, err)
		}
	}
}

// Zero values that mean something survive; empty groups do not clutter.
func TestDocumentKeepsMeaningfulZeros(t *testing.T) {
	s := Phase1("zeros")
	off := false
	s.Clusters = []ClusterOverride{{Key: "dc-01/cluster-01", ClusterSpec: ClusterSpec{Dedup: &off, VMs: VMSpec{PerHost: IntPtr(0), Rightsizing: &Rightsizing{}}}}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	doc, err := Document(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"dedup: false", "perHost: 0", "rightsizing: {}"} {
		if !strings.Contains(string(doc), want) {
			t.Errorf("want %q in\n%s", want, doc)
		}
	}
	for _, not := range []string{"null", "vary:", "auth", "tls", "latency"} {
		if strings.Contains(string(doc), not) {
			t.Errorf("did not want %q in\n%s", not, doc)
		}
	}
	back, _, probs := ReadDocument(doc)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	if err := back.Validate(); err != nil {
		t.Fatal(err)
	}
	if jsonOf(t, s) != jsonOf(t, back) {
		t.Errorf("changed:\n%s\n%s", jsonOf(t, s), jsonOf(t, back))
	}
}

const sample = `seed: lab
datacenters:
  - name: dc-01
    clusters: 2
clusters:
  - key: dc-01/cluster-01
    hosts: 4
    host:
      threads: 32
  - key: dc-01/cluster-02
    vmRoles: {1: idle}
`

func problems(t *testing.T, text string) []Problem {
	t.Helper()
	s, d, probs := ReadDocument([]byte(text))
	if len(probs) > 0 {
		return probs
	}
	if err := s.Validate(); err != nil {
		return []Problem{d.Locate(err)}
	}
	return nil
}

func wantProblem(t *testing.T, text string, line int, key, msg string) {
	t.Helper()
	probs := problems(t, text)
	for _, p := range probs {
		if p.Line == line && p.Key == key && strings.Contains(p.Msg, msg) {
			return
		}
	}
	t.Errorf("want line %d, %s: %q; got %+v", line, key, msg, probs)
}

// Every problem is on the line it is about, in words.
func TestDocumentProblemsHaveLines(t *testing.T) {
	if p := problems(t, sample); p != nil {
		t.Fatalf("the sample has problems: %v", p)
	}
	edit := func(old, new string) string {
		if !strings.Contains(sample, old) {
			t.Fatalf("%q is not in the sample", old)
		}
		return strings.Replace(sample, old, new, 1)
	}
	wantProblem(t, edit("    host:\n", "    hostz:\n"), 8, "clusters[dc-01/cluster-01].hostz", `There is no setting "hostz" here. Allowed: key, seedEpoch`)
	wantProblem(t, edit("threads: 32", "threads: many"), 9, "clusters[dc-01/cluster-01].host.threads", "Must be a whole number, not many.")
	wantProblem(t, edit("hosts: 4", "hosts: 2"), 7, "clusters[dc-01/cluster-01].hosts", "Hosts must be at least 3")
	wantProblem(t, edit("threads: 32", "threads: -1"), 9, "clusters[dc-01/cluster-01].host.threads", "Host.threads must be at least 1")
	wantProblem(t, edit("{1: idle}", "{1: busy}"), 11, "clusters[dc-01/cluster-02].vmRoles.1", `"busy" is not a valid role`)
	wantProblem(t, edit("{1: idle}", "{900: idle}"), 11, "clusters[dc-01/cluster-02].vmRoles.900", "outside the cluster's VM range")
	wantProblem(t, edit("key: dc-01/cluster-02", "key: dc-01/cluster-07"), 10, "clusters[dc-01/cluster-07].key", "is not a cluster the datacenters generate")
	wantProblem(t, edit("    hosts: 4\n", "    hosts: 4\n    hosts: 5\n"), 8, "clusters[dc-01/cluster-01].hosts", `"hosts" is given twice; it is first on line 7`)
	wantProblem(t, edit("    host:\n", "\thost:\n"), 8, "", "Indent with spaces, not tabs.")
	wantProblem(t, edit("seed: lab\n", ""), 1, "", "Seed is required")
	wantProblem(t, sample+"removed: [dc-01/cluster-05]\n", 12, "removed[1]", "is not a cluster the datacenters generate")
	wantProblem(t, sample+"vary:\n  hosts: [2]\n", 13, "vary.hosts", "Vary.hosts values must be at least 3")
	wantProblem(t, sample+"conditions:\n  - kind: slow\n    which: perf\n", 13, "conditions[1]", "Slowness needs a delay above zero")
	wantProblem(t, sample+"nonsense: 1\n", 12, "nonsense", `There is no setting "nonsense" here. Allowed: seed, telemetrySeed, domain`)
	if p := problems(t, sample+"nonsense: 1\n"); len(p) == 1 && strings.Contains(p[0].Msg, "auth") {
		t.Errorf("the allowed list names a deployment setting: %s", p[0].Msg)
	}
	wantProblem(t, "", 1, "", "The document is empty")
	wantProblem(t, "- a\n- b\n", 1, "", "must be settings")
	wantProblem(t, sample+"---\nseed: other\n", 12, "", "second document")
}
