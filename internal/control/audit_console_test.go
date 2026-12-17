package control

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// A condition's id is what its button turns off, so a document may not give
// one an id the button cannot name (below zero), or one so high that the
// ids given after it run out.
func TestConfigRefusesConditionIDsNoButtonCanTurnOff(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	for _, id := range []int{-1, math.MaxInt32 + 1, math.MaxInt64} {
		edited := doc + fmt.Sprintf("conditions:\n  - id: %d\n    kind: perfdown\n", id)
		p := configPlan(t, c, edited)
		if !strings.Contains(problemText(p), "id") || p.Extra["valid"] == true {
			t.Errorf("id %d was accepted: %s", id, sumText(p))
		}
		r, err := c.TaskRun("config", params(t, map[string]any{"yaml": edited}), nil, true, Caller{})
		if err != nil || r.Outcome != nil || len(r.Errors) == 0 {
			t.Errorf("id %d was applied: %+v %v", id, r, err)
		}
		if n := len(c.Faults().On); n != 0 {
			t.Fatalf("id %d switched %d conditions on", id, n)
		}
	}
	// an id in range still applies, and its button turns it off
	edited := doc + "conditions:\n  - id: 7\n    kind: perfdown\n"
	if r := applyConfig(t, c, edited); r.Outcome == nil {
		t.Fatalf("id 7 was not applied: %+v", r)
	}
	if _, err := c.ConditionOff(7); err != nil {
		t.Fatalf("id 7 cannot be turned off: %v", err)
	}
	// the highest id there is leaves ids for what is switched on after it
	edited = doc + fmt.Sprintf("conditions:\n  - id: %d\n    kind: slow\n    which: inv\n    fixedMs: 5\n", math.MaxInt32)
	if r := applyConfig(t, c, edited); r.Outcome == nil {
		t.Fatalf("the highest id was not applied: %+v", r)
	}
	must(t, c, "fault", map[string]string{"preset": "error"}, nil)
	on := c.Faults().On
	if len(on) != 2 {
		t.Fatalf("switched on: %+v", on)
	}
	for _, cond := range on {
		if _, err := c.ConditionOff(cond.ID); err != nil {
			t.Fatalf("id %d cannot be turned off: %v", cond.ID, err)
		}
	}
}
