package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// The fault form and planner, the projection and the compatibility list
// follow the release being served, also after it is changed.
func TestConsoleFamiliesFollowRelease(t *testing.T) {
	const family = "object-store-vsan-cluster"
	sc := small(t)
	sc.VCenter = scenario.Version{Preset: "9.1.1"}
	c := newCtl(t, sc, "", "t")
	fault := map[string]any{"kind": scenario.CondError, "which": scenario.WhichOne, "one": family}

	check := func(has bool) {
		t.Helper()
		kinds := 69
		if has {
			kinds = 70
		}
		form, err := c.TaskForm("fault", nil, Caller{})
		if err != nil {
			t.Fatal(err)
		}
		more := form.Options["more"].([][2]string)
		listed := slices.ContainsFunc(more, func(o [2]string) bool { return o[0] == family })
		if listed != has || form.Options["kinds"] != kinds {
			t.Errorf("fault form: listed %v of %v kinds, want %v of %d", listed, form.Options["kinds"], has, kinds)
		}
		topo := c.applied().topo
		proj := Project(c.cat, topo)
		projected := slices.ContainsFunc(proj.Families, func(f FamilyProj) bool { return f.Family == family })
		if projected != has || proj.All.Kinds != kinds {
			t.Errorf("projection: family %v, %d kinds, want %v, %d", projected, proj.All.Kinds, has, kinds)
		}
		rows, _ := c.Supported()
		if !slices.ContainsFunc(rows, func(r SupportRow) bool {
			return strings.Contains(r.Part, fmt.Sprintf("all %d kinds", kinds))
		}) {
			t.Errorf("compatibility list does not say %d kinds: %+v", kinds, rows)
		}
	}

	check(false)
	if r := do(t, c, "fault", nil, fault); r.Outcome != nil || r.Errors["one"] == "" {
		t.Errorf("9.1.1 took a fault about %s: %+v", family, r)
	}

	must(t, c, "vcenter-version", nil, map[string]any{"vc": "9.1.2", "hosts": "all"})
	check(true)
	must(t, c, "fault", nil, fault)

	// the fault is about data 9.1.1 does not have
	r := do(t, c, "vcenter-version", nil, map[string]any{"vc": "9.1.1", "hosts": "all"})
	if r.Outcome != nil || !strings.Contains(r.Errors["vc"], "Turn that off first") {
		t.Errorf("switched to 9.1.1 with a fault about %s on: %+v", family, r)
	}
	check(true)
}
