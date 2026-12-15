package scenario

import (
	"fmt"
	"strings"
	"testing"
)

// A VM has one SCSI controller, so more disks than it takes are refused by
// Validate, with the limit named, instead of failing when the VM is built.
func TestDisksPerVMLimit(t *testing.T) {
	doc := func(n int) string {
		return fmt.Sprintf("seed: lab\ndatacenters:\n  - name: dc-01\n    clusters: 1\ndefaults:\n  vms:\n    perHost: 1\n    disksPerVM: %d\n", n)
	}
	if probs := problems(t, doc(MaxDisksPerVM)); len(probs) > 0 {
		t.Fatalf("%d disks refused: %+v", MaxDisksPerVM, probs)
	}
	probs := problems(t, doc(MaxDisksPerVM+1))
	if len(probs) != 1 || !strings.Contains(probs[0].Msg, "disksPerVM can be at most 29") || probs[0].Line != 8 {
		t.Fatalf("%+v", probs)
	}
	// in one cluster's settings too
	over := doc(1) + "clusters:\n  - key: dc-01/cluster-01\n    vms: {disksPerVM: 32}\n"
	if probs := problems(t, over); len(probs) != 1 || !strings.Contains(probs[0].Msg, "at most 29") {
		t.Fatalf("override: %+v", probs)
	}
}
