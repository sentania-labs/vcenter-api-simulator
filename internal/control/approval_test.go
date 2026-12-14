package control

import (
	"strings"
	"testing"
	"time"
)

func replaceRaw(t *testing.T, c *Controller, key string) []byte {
	t.Helper()
	form, err := c.TaskForm("replace-everything", nil, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["start"], form.Values["key"] = "tiny", key
	return params(t, form.Values)
}

// A yes is for the change that was shown: other values, another time, another
// session, a second use, an old one or a made-up one are not a yes.
func TestApprovalIsBoundToWhatWasShown(t *testing.T) {
	ck := &clock{t: time.Date(2026, 11, 12, 14, 31, 0, 0, time.UTC)}
	c := newCtlAt(t, small(t), "", "t", ck.now)
	raw := replaceRaw(t, c, "lab-b")
	other := replaceRaw(t, c, "lab-c")
	at := ck.now().Add(10 * time.Minute)
	later := at.Add(time.Minute)
	me := Caller{Session: "s1"}

	ask := func(raw []byte, at *time.Time, who Caller) string {
		r, err := c.TaskRun("replace-everything", raw, at, "", who)
		if err != nil || r.Confirm == nil || r.Confirm.Approval == "" {
			t.Fatalf("no box: %+v %v", r, err)
		}
		return r.Confirm.Approval
	}
	refused := func(name string, raw []byte, at *time.Time, tok string, who Caller) {
		t.Helper()
		r, err := c.TaskRun("replace-everything", raw, at, tok, who)
		if err != nil || r.Confirm == nil || r.Scheduled != nil || r.Outcome != nil {
			t.Errorf("%s was accepted: %+v %v", name, r, err)
		}
	}
	refused("an invented token", raw, &at, "yes", me)
	refused("a boolean-style yes", raw, &at, "true", me)
	refused("other values", other, &at, ask(raw, &at, me), me)
	refused("another time", raw, &later, ask(raw, &at, me), me)
	refused("a scheduled approval for right away", raw, nil, ask(raw, &at, me), me)
	refused("another session", raw, &at, ask(raw, &at, me), Caller{Session: "s2"})
	tok := ask(raw, &at, me)
	ck.add(approvalLife + time.Second)
	at2, later2 := at.Add(approvalLife+time.Second), later
	_ = later2
	refused("an old approval", raw, &at2, tok, me)
	ck.add(-(approvalLife + time.Second))

	tok = ask(raw, &at, me)
	if r, err := c.TaskRun("replace-everything", raw, &at, tok, me); err != nil || r.Scheduled == nil {
		t.Fatalf("the right approval was refused: %+v %v", r, err)
	}
	refused("a second use", raw, &at, tok, me)
	if n := len(c.Home().Scheduled); n != 1 {
		t.Fatalf("%d scheduled", n)
	}

	// an early run needs its own approval, for that entry
	id := c.Home().Scheduled[0].ID
	r, err := c.ScheduledNow(id, tok, me)
	if err != nil || r.Confirm == nil || r.Outcome != nil {
		t.Fatalf("the scheduling approval ran it early: %+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "right now")
	if r, err = c.ScheduledNow(id, r.Confirm.Approval, Caller{Session: "s2"}); err != nil || r.Confirm == nil {
		t.Fatalf("another session ran it early: %+v %v", r, err)
	}
}

// A replacement that was approved against one inventory must not run by itself
// against another: it waits for a new yes and says so.
func TestScheduledReplacementStopsWhenTheInventoryChanged(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, c *Controller){
		"a cluster was added": func(t *testing.T, c *Controller) {
			must(t, c, "add-cluster", nil, map[string]any{"hosts": 3, "vms": 1})
		},
		"a cluster was swapped for another of the same size": func(t *testing.T, c *Controller) {
			if _, err := c.RemoveCluster("dc-01/cluster-01"); err != nil {
				t.Fatal(err)
			}
			must(t, c, "add-cluster", nil, map[string]any{"hosts": 4, "vms": 1})
		},
	} {
		t.Run(name, func(t *testing.T) {
			ck := &clock{t: time.Date(2026, 11, 12, 14, 31, 0, 0, time.UTC)}
			c := newCtlAt(t, small(t), "", "t", ck.now)
			must(t, c, "add-cluster", nil, map[string]any{"hosts": 3, "vms": 1})
			raw := replaceRaw(t, c, "lab-b")
			at := ck.now().Add(10 * time.Minute)
			r, _ := c.TaskRun("replace-everything", raw, &at, "", Caller{})
			r, err := c.TaskRun("replace-everything", raw, &at, r.Confirm.Approval, Caller{})
			if err != nil || r.Scheduled == nil {
				t.Fatalf("%+v %v", r, err)
			}
			id := r.Scheduled.ID
			change(t, c)
			before := identities(c)

			ck.add(11 * time.Minute)
			c.fire(id)
			if got := identities(c); len(got) != len(before) {
				t.Fatal("the timer replaced an inventory nobody had approved")
			}
			for k, v := range before {
				if identities(c)[k] != v {
					t.Fatalf("%s changed", k)
				}
			}
			s := c.Home().Scheduled
			if len(s) != 1 || !s[0].NeedsConfirm {
				t.Fatalf("not listed as needing a new yes: %+v", s)
			}
			wantContains(t, history(c), "Not done: the change scheduled for")
			wantContains(t, history(c), "approve it again")

			// "Do it now" asks about what is there now, and then works
			r, err = c.ScheduledNow(id, "", Caller{})
			if err != nil || r.Confirm == nil {
				t.Fatalf("no box: %+v %v", r, err)
			}
			if r, err = c.ScheduledNow(id, r.Confirm.Approval, Caller{}); err != nil || r.Outcome == nil {
				t.Fatalf("approved run: %+v %v", r, err)
			}
			if len(c.Home().Scheduled) != 0 {
				t.Error("still listed")
			}
		})
	}
}

// The box says everything that goes, including shared datastores.
func TestReplaceBoxNamesTheDatastores(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	must(t, c, "add-nfs", nil, map[string]any{"name": "nfs-a", "server": "10.0.0.5", "path": "/exports/a", "cluster": "all"})
	r, err := c.TaskRun("replace-everything", replaceRaw(t, c, "lab-b"), nil, "", Caller{})
	if err != nil || r.Confirm == nil {
		t.Fatalf("%+v %v", r, err)
	}
	wantContains(t, strings.Join(r.Confirm.Body, "\n"), "shared datastore")
}
