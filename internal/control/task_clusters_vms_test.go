package control

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

func vmNamesOf(c *Controller) []string {
	var out []string
	for _, cl := range c.applied().topo.Clusters() {
		for _, vm := range cl.LiveVMs() {
			out = append(out, vm.Name)
		}
	}
	sort.Strings(out)
	return out
}

// The host forms count the VMs that really come and go. A VM Activity added
// has the number the next host's VM would have, so adding that host adds no
// VM and removing it deletes none; the previews say so.
func TestHostPreviewsCountTheVMsThatReallyChange(t *testing.T) {
	sc := small(t) // four hosts with one VM each
	sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", AddedVMs: []int{5}}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	c := newCtl(t, sc, "", "t")
	q := map[string]string{"cluster": "dc-01/cluster-01"}
	five := vmNamesOf(c)
	if len(five) != 5 {
		t.Fatalf("the cluster has %d VMs, want 5", len(five))
	}

	add := preview(t, c, "add-hosts", q, map[string]any{"n": 1})
	if strings.Contains(add, "gets 1 VM") {
		t.Errorf("adding a host promises a VM that is not added:\n%s", add)
	}
	wantContains(t, add, "No VM is added")
	must(t, c, "add-hosts", q, map[string]any{"n": 1})
	if got := vmNamesOf(c); !reflect.DeepEqual(got, five) {
		t.Fatalf("adding the host changed the VMs to %v", got)
	}

	remove := preview(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx05"}})
	if strings.Contains(remove, "1 VM as deleted") || strings.Contains(remove, "to 4 VMs") {
		t.Errorf("removing the host predicts a deletion that does not happen:\n%s", remove)
	}
	wantContains(t, remove, "No VM is deleted")
	must(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx05"}})
	if got := vmNamesOf(c); !reflect.DeepEqual(got, five) {
		t.Fatalf("removing the host changed the VMs to %v", got)
	}

	// two more hosts bring one VM, not two; taking both away deletes that one
	add = preview(t, c, "add-hosts", q, map[string]any{"n": 2})
	wantContains(t, add, "1 VM is added")
	must(t, c, "add-hosts", q, map[string]any{"n": 2})
	if got := vmNamesOf(c); len(got) != 6 {
		t.Fatalf("two more hosts leave %d VMs, want 6", len(got))
	}
	remove = preview(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx06", "esx07"}})
	wantContains(t, remove, "from 6 to 5 VMs")
	wantContains(t, remove, "1 VM as deleted")
	must(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx06", "esx07"}})
	if got := vmNamesOf(c); !reflect.DeepEqual(got, five) {
		t.Fatalf("removing both hosts left %v", got)
	}
}

// With nothing added or removed by Activity the forms read as before.
func TestHostPreviewsWithoutActivityVMs(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	q := map[string]string{"cluster": "dc-01/cluster-01"}
	wantContains(t, preview(t, c, "add-hosts", q, map[string]any{"n": 1}), "The new host is called esx05 and gets 1 VM.")
	must(t, c, "add-hosts", q, map[string]any{"n": 1})
	remove := preview(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx05"}})
	wantContains(t, remove, "from 5 to 4 VMs")
	wantContains(t, remove, "that host and 1 VM as deleted: the cluster's highest-numbered ones")
}
