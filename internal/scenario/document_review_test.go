package scenario

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A second document after ---, readable or not, is a problem.
func TestDocumentSecondDocumentAlwaysAProblem(t *testing.T) {
	wantProblem(t, sample+"---\nseed: [\n", 13, "", "a second document starts, and it cannot be read")
	wantProblem(t, sample+"---\n\tbad: tab\n", 13, "", "Indent with spaces")
	if _, _, probs := ReadDocument([]byte(sample + "---\nseed: [\n")); len(probs) != 1 {
		t.Errorf("%+v", probs)
	}
}

// Two errors on one line of a flow map each name their own setting.
func TestDocumentFlowMapProblemsNameTheirSetting(t *testing.T) {
	text := strings.Replace(sample, "    host:\n      threads: 32\n", "    host: {threads: many, speed: 3}\n", 1)
	probs := problems(t, text)
	keys := map[string]bool{}
	for _, p := range probs {
		if p.Line == 8 {
			keys[p.Key] = true
		}
	}
	if !keys["clusters[dc-01/cluster-01].host.threads"] || !keys["clusters[dc-01/cluster-01].host.speed"] {
		t.Errorf("%+v", probs)
	}
}

// A value used through aliases where it does not fit is reported where it
// is used, not twice at the anchor.
func TestDocumentAliasProblemsAtTheirUse(t *testing.T) {
	text := "seed: &s lab\n" +
		"datacenters:\n" +
		"  - name: dc-01\n" +
		"    clusters: 1\n" +
		"defaults:\n" +
		"  hosts: *s\n" +
		"  host:\n" +
		"    threads: *s\n"
	_, _, probs := ReadDocument([]byte(text))
	got := map[string]int{}
	for _, p := range probs {
		got[p.Key] = p.Line
	}
	if got["defaults.hosts"] != 6 || got["defaults.host.threads"] != 8 || len(probs) != 2 {
		t.Errorf("%+v", probs)
	}
}

// quick runs f, whose own checks hold in every build, and fails when it
// took too long. Two seconds is the speed check, on an ordinary build only:
// the race detector's instrumentation makes the same work several times
// slower, so under it only the watchdog is left, for work that is no longer
// bounded at all (#108). The watchdog is active in both builds: f that has
// not returned by then fails the test there and is not waited for.
func quick(t *testing.T, name string, f func()) {
	t.Helper()
	limit := 2 * time.Second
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

// Documents built to make the reader work far beyond their size are
// refused before the strict decode, quickly, in a sentence.
func TestDocumentStructureBudget(t *testing.T) {
	var b strings.Builder
	b.WriteString("seed: lab\nvary:\n")
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&b, "  k%d: 1\n", i)
	}
	wide := b.String()
	deep := "seed: lab\nx: " + strings.Repeat("[", 200) + strings.Repeat("]", 200) + "\n"
	bomb := "a: &a [x, x, x, x, x, x, x, x, x, x]\n"
	prev := "a"
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("b%d", i)
		bomb += fmt.Sprintf("%s: &%s [*%s, *%s, *%s, *%s, *%s, *%s, *%s, *%s, *%s, *%s]\n", name, name, prev, prev, prev, prev, prev, prev, prev, prev, prev, prev)
		prev = name
	}
	for name, text := range map[string]string{"one huge mapping": wide, "deep nesting": deep, "alias bomb": bomb} {
		quick(t, name, func() {
			_, _, probs := ReadDocument([]byte(text))
			if len(probs) != 1 || !strings.Contains(probs[0].Msg, "too large or too deeply nested") {
				t.Errorf("%s: %+v", name, probs)
			}
		})
	}
}

// Thousands of mistakes come back quickly, the first ones listed and the
// rest counted.
func TestDocumentThousandsOfProblems(t *testing.T) {
	var b strings.Builder
	b.WriteString("seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 1\nclusters:\n")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "  - key: dc-01/cluster-01\n    speed%d: 1\n", i)
	}
	quick(t, "5000 unknown settings", func() {
		_, _, probs := ReadDocument([]byte(b.String()))
		if len(probs) != maxProblems+1 || !strings.Contains(probs[maxProblems].Msg, "And 4950 more problems") {
			t.Errorf("%d problems; last %+v", len(probs), probs[len(probs)-1])
		}
	})
}

// A few lines that ask for an enormous inventory are refused by counting,
// before anything is made.
func TestDocumentEnormousInventory(t *testing.T) {
	for name, text := range map[string]string{
		"clusters":           "seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 1000000000000\n",
		"hosts and VMs":      "seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 2\ndefaults:\n  hosts: 100000000\n  vms: {perHost: 100000000}\n",
		"overflowing counts": "seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 9223372036854775807\ndefaults:\n  hosts: 9223372036854775807\n  host: {threads: 9223372036854775807}\n",
		"a drawn range":      "seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 3\nvary:\n  vmsPerHost: {min: 0, max: 2000000000}\n",
	} {
		quick(t, name, func() {
			probs := problems(t, text)
			if len(probs) != 1 || !strings.Contains(probs[0].Msg, "the simulator builds at most 1,000,000") {
				t.Errorf("%s: %+v", name, probs)
			}
		})
	}
	// the largest example is well inside
	s, err := Load("../../examples/scenarios/scale-100.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSize(); err != nil {
		t.Error(err)
	}
}

// Settings a document may not carry are refused from its structure,
// written as keys or merged in, and nothing of their values is said.
func TestDocumentRefusesBeforeDecoding(t *testing.T) {
	refuse := map[string]string{"auth": "not here (auth)", "tls": "not here (tls)"}
	for name, text := range map[string]string{
		"a key":              sample + "auth:\n  users: [{name: x, password: hunter2-secret}]\n",
		"a wrong kind":       sample + "tls:\n  keyFile: [hunter2-secret]\n",
		"a merge key":        "<<: {auth: {users: [{name: x, password: hunter2-secret}]}}\n" + sample,
		"a merged anchor":    "x: &m {tls: {keyFile: hunter2-secret}}\n" + sample + "<<: *m\n",
		"a list of merges":   sample + "<<: [{seed: lab}, {auth: {users: 7}}]\n",
		"a quoted key":       sample + "\"auth\": {users: hunter2-secret}\n",
		"an aliased key":     sample + "y: &k auth\n*k : {users: hunter2-secret}\n",
		"a merge of a merge": "x: &m {<<: {auth: hunter2-secret}}\n" + sample + "<<: *m\n",
	} {
		s, d, probs := ReadDocumentRefusing([]byte(text), refuse)
		found := false
		for _, p := range probs {
			if strings.Contains(p.Msg, "hunter2") {
				t.Errorf("%s: a value is quoted: %+v", name, p)
			}
			found = found || strings.HasPrefix(p.Msg, "not here")
		}
		if !found || s != nil || d == nil {
			t.Errorf("%s: not refused: %+v", name, probs)
		}
	}
}
