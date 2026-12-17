package scenario

import (
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A scenario file cut off right after "clusters:" must not start as an
// empty vCenter: the missing number is said, with its line.
func TestClustersWithNoValueIsRefused(t *testing.T) {
	const text = "seed: s\ndatacenters:\n  - name: dc-01\n    clusters: "
	if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "line 4: clusters has no value") {
		t.Errorf("Parse of a file cut off after clusters: %v", err)
	}
	s, _, probs := ReadDocument([]byte(text))
	if s != nil || len(probs) != 1 || probs[0].Line != 4 || !strings.Contains(probs[0].Msg, "clusters has no value") {
		t.Errorf("ReadDocument of a file cut off after clusters: %+v, %+v", s, probs)
	}
	// a datacenter that leaves clusters out, or asks for none, is still fine
	for _, ok := range []string{"seed: s\ndatacenters:\n  - name: dc-01\n", "seed: s\ndatacenters: [{name: dc-01, clusters: 0}]\n"} {
		if _, err := Parse([]byte(ok)); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
}

// A fraction where a count belongs is a mistake, not the count rounded down.
func TestFractionalCountIsRefused(t *testing.T) {
	for text, want := range map[string]string{
		"seed: s\ndatacenters:\n  - name: dc-01\n    clusters: 1.5\n":                   "line 4: clusters: 1.5 is not a whole number",
		"seed: s\ndatacenters: [{name: dc-01, clusters: 1}]\ndefaults:\n  hosts: 4.5\n": "line 4: hosts: 4.5 is not a whole number",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q): %v, want %q", text, err, want)
		}
		s, _, probs := ReadDocument([]byte(text))
		if s != nil || len(probs) != 1 || probs[0].Line != 4 || !strings.Contains("line 4: "+probs[0].Msg, want) {
			t.Errorf("ReadDocument(%q): %+v, %+v", text, s, probs)
		}
	}
	// a whole number written with a point reads as before
	s, err := Parse([]byte("seed: s\ndatacenters: [{name: dc-01, clusters: 2.0}]\n"))
	if err != nil || s.Datacenters[0].Clusters != 2 {
		t.Errorf("clusters: 2.0: %+v, %v", s, err)
	}
}

// A fraction or a missing count that reaches a count through an alias
// (*name) or a merge key (<<) is refused where it is used, as one written
// there is.
func TestCountThroughAliasOrMergeIsChecked(t *testing.T) {
	const dc = "datacenters: [{name: dc-01, clusters: 1}]\n"
	for _, c := range []struct {
		text string
		line int
		want string
	}{
		{"seed: &n 1.5\ndatacenters: [{name: dc-01, clusters: *n}]\n", 2, "clusters: 1.5 is not a whole number"},
		{"seed: &n 4.5\n" + dc + "defaults:\n  hosts: *n\n", 4, "hosts: 4.5 is not a whole number"},
		{"seed: s\nremoved: &n\ndatacenters:\n  - name: dc-01\n    clusters: *n\n", 5, "clusters has no value"},
		// a list used through an alias, an alias inside it, and merge keys
		{"seed: s\nremoved: &r [1.5]\n" + dc + "vary:\n  hosts: *r\n", 5, "hosts: 1.5 is not a whole number"},
		{"seed: &n 4.5\nremoved: &r [*n]\n" + dc + "vary:\n  hosts: *r\n", 5, "hosts: 4.5 is not a whole number"},
		{"seed: s\n" + dc + "defaults:\n  <<: {hosts: 4.5}\n", 4, "hosts: 4.5 is not a whole number"},
		{"seed: s\n" + dc + "defaults:\n  <<: [{dedup: true}, {hosts: 4.5}]\n", 4, "hosts: 4.5 is not a whole number"},
		{"seed: &n 4.5\n" + dc + "defaults:\n  <<:\n    <<: {hosts: *n}\n", 4, "hosts: 4.5 is not a whole number"},
	} {
		want := "line " + strconv.Itoa(c.line) + ": " + c.want
		if _, err := Parse([]byte(c.text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q): %v, want %q", c.text, err, want)
		}
		s, _, probs := ReadDocument([]byte(c.text))
		if s != nil || len(probs) != 1 || probs[0].Line != c.line || !strings.Contains(probs[0].Msg, c.want) {
			t.Errorf("ReadDocument(%q): %+v, %+v, want %q", c.text, s, probs, want)
		}
	}
	// a mapping used through an alias is checked at the anchor and at the use
	_, _, probs := ReadDocument([]byte("seed: s\ndatacenters:\n  - &d {name: dc-01, clusters: 1.5}\n  - *d\n"))
	if len(probs) != 2 || probs[0].Line != 3 || probs[1].Line != 4 {
		t.Errorf("a datacenter used twice: %+v", probs)
	}
	// what the decoder does not take from a merge is not a problem: a
	// setting written beside the merge, or given by an earlier merge
	for _, ok := range []string{
		"seed: s\n" + dc + "defaults:\n  <<: {hosts: 4.5}\n  hosts: 4\n",
		"seed: s\n" + dc + "defaults:\n  <<: [{hosts: 4}, {hosts: 4.5}]\n",
		"seed: &n 3\ndatacenters: [{name: dc-01, clusters: *n}]\n",
	} {
		s, err := Parse([]byte(ok))
		if err != nil {
			t.Errorf("Parse(%q): %v", ok, err)
			continue
		}
		if s.Defaults.Hosts != 0 && s.Defaults.Hosts != 4 {
			t.Errorf("Parse(%q): hosts %d", ok, s.Defaults.Hosts)
		}
		if s, _, probs := ReadDocument([]byte(ok)); s == nil || len(probs) != 0 {
			t.Errorf("ReadDocument(%q): %+v", ok, probs)
		}
	}
}

// An anchor used many times over is checked once for each place it is
// used, not once for each path to it.
func TestCountCheckOfNestedAliasesIsQuick(t *testing.T) {
	text := "seed: s\n" + "datacenters: [{name: dc-01, clusters: 1}]\nremoved:\n  - &a0 [1.5, 1.5]\n"
	for i := 1; i <= 40; i++ {
		text += "  - &a" + strconv.Itoa(i) + " [*a" + strconv.Itoa(i-1) + ", *a" + strconv.Itoa(i-1) + "]\n"
	}
	var top yaml.Node
	if err := yaml.Unmarshal([]byte(text), &top); err != nil {
		t.Fatal(err)
	}
	quick(t, "numberProblems", func() { numberProblems(top.Content[0]) })
}
