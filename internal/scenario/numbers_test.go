package scenario

import (
	"strings"
	"testing"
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
