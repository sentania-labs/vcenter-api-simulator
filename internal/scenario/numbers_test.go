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
