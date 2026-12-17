package control

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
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

// A scheduled document was looked at when it was scheduled. If, by the time
// it is due, it would remove inventory that it did not remove then, it
// stops and says so instead of removing it unasked: by the timer and by
// "Do it now" alike.
func TestScheduledConfigStopsWhenItWouldRemoveMore(t *testing.T) {
	for _, how := range []string{"now", "timer"} {
		t.Run(how, func(t *testing.T) {
			ck := &clock{t: time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)}
			c := newCtlAt(t, small(t), "", "t", ck.now)
			doc, base := configForm(t, c)
			edited := doc + "domain: lab.example.com\n"
			if p := configPlan(t, c, edited); p.Extra["danger"] != 0 || !strings.Contains(sumText(p), "DNS domain") {
				t.Fatalf("not a harmless domain edit: %s%s", sumText(p), problemText(p))
			}
			raw := params(t, map[string]any{"yaml": edited, "base": base})
			at := ck.now().Add(10 * time.Minute)
			// it removes nothing, so it is scheduled without a yes
			r, err := c.TaskRun("config", raw, &at, false, Caller{})
			if err != nil || r.Scheduled == nil {
				t.Fatalf("not scheduled: %+v %v", r, err)
			}
			must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 3, "vms": 1})
			clusters := len(c.Clusters().Rows)
			if how == "now" {
				r, err = c.ScheduledNow(r.Scheduled.ID)
				if err != nil || r.Outcome != nil || !r.Failed {
					t.Fatalf("made without a review: %+v %v", r, err)
				}
			} else {
				ck.add(11 * time.Minute)
				c.fire(r.Scheduled.ID)
			}
			if got := len(c.Clusters().Rows); got != clusters {
				t.Fatalf("%d clusters became %d\n%s", clusters, got, history(c))
			}
			if c.applied().sc.DNSDomain() == "lab.example.com" || len(c.Home().Scheduled) != 0 {
				t.Fatalf("half done or still waiting\n%s", history(c))
			}
			f := c.Home().Failure
			if f == nil || !strings.Contains(f.Why, "remove") || f.Route != "/config" {
				t.Fatalf("no failure that says why: %+v", f)
			}
		})
	}
}

// What was agreed to when a document was scheduled is what it may remove:
// one that was confirmed for one datastore does not take a cluster with it.
func TestScheduledConfigRemovesOnlyWhatWasAgreed(t *testing.T) {
	ck := &clock{t: time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)}
	c := newCtlAt(t, small(t), "", "t", ck.now)
	must(t, c, "add-nfs", nil, map[string]any{"name": "nfs-a", "server": "192.0.2.5", "path": "/exports/a", "cluster": "all"})
	doc, base := configForm(t, c)
	raw := params(t, map[string]any{"yaml": cut(doc, "    nfs:"), "base": base})
	at := ck.now().Add(30 * time.Minute)
	r, err := c.TaskRun("config", raw, &at, true, Caller{})
	if err != nil || r.Scheduled == nil {
		t.Fatalf("not scheduled: %+v %v", r, err)
	}
	must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 3, "vms": 1})
	clusters := len(c.Clusters().Rows)
	if r, err = c.ScheduledNow(r.Scheduled.ID); err != nil || !r.Failed {
		t.Fatalf("made without a review: %+v %v", r, err)
	}
	if _, ok := allIDs(c)["nfs/nfs-a"]; !ok || len(c.Clusters().Rows) != clusters {
		t.Fatalf("something was removed\n%s", history(c))
	}
}

// An id the simulator gives out is one no condition has. Two ids typed
// either side of the middle of the range leave the counter just under the
// second one, and the next id given out steps over it.
func TestConditionIDsGivenOutAreUnused(t *testing.T) {
	const low, high = math.MaxInt32 / 2, math.MaxInt32/2 + 1
	two := fmt.Sprintf("conditions:\n  - id: %d\n    kind: perfdown\n  - id: %d\n    kind: slow\n    which: inv\n    fixedMs: 5\n", low, high)
	distinct := func(c *Controller, want int) {
		t.Helper()
		on := c.Faults().On
		seen := map[int]bool{}
		for _, cond := range on {
			if cond.ID <= 0 || seen[cond.ID] {
				t.Fatalf("id %d is given twice or not at all: %+v", cond.ID, on)
			}
			seen[cond.ID] = true
		}
		if len(on) != want {
			t.Fatalf("%d conditions switched on, want %d: %+v", len(on), want, on)
		}
	}
	// a fault switched on straight after the document
	c := newCtl(t, small(t), "", "t")
	doc, _ := configForm(t, c)
	if r := applyConfig(t, c, doc+two); r.Outcome == nil {
		t.Fatalf("the two ids were not applied: %+v", r)
	}
	must(t, c, "fault", map[string]string{"preset": "error"}, nil)
	distinct(c, 3)
	// a condition without an id in the same document
	c = newCtl(t, small(t), "", "t")
	doc, _ = configForm(t, c)
	edited := doc + two + "  - kind: slow\n    which: perf\n    fixedMs: 5\n"
	if p := configPlan(t, c, edited); p.Extra["valid"] != true {
		t.Fatalf("the document is refused: %s", problemText(p))
	}
	if r := applyConfig(t, c, edited); r.Outcome == nil {
		t.Fatalf("the document was not applied: %+v", r)
	}
	distinct(c, 3)
}
