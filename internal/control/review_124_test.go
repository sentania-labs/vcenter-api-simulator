package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/life"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// A scenario just under the size limit: Add VM stops before the saved
// scenario would be one a restart refuses.
func TestAddVMNeverSavesAScenarioTooLargeToStart(t *testing.T) {
	sc := func() *scenario.Scenario {
		s := small(t)
		s.Vary.VMsPerHost = &scenario.Range{Min: 124983, Max: 124983}
		s.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01"}}
		s.Clusters[0].VMs.PerHost = scenario.IntPtr(0)
		if err := s.Validate(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	dir := t.TempDir()
	clk := &clock{t: monday9}
	c := newCtlAt(t, sc(), dir, "h", clk.now)
	if n := len(vmNamesOf(c)); n != 0 {
		t.Fatalf("the inventory has %d VMs, want none", n)
	}
	if _, err := c.ActivityStart(true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActivityLimits(0, 5); err != nil {
		t.Fatal(err)
	}
	var refused *ActDone
	for i := 0; i < 3; i++ {
		out, err := c.ActivityDoNow("dc-01/cluster-01", life.Adds, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := clone(c.applied().sc).Validate(); err != nil {
			t.Fatalf("after add %d (%q) the scenario no longer starts: %v", i+1, out.Done, err)
		}
		if strings.Contains(out.Done, "Not done") {
			refused = out
			break
		}
	}
	if refused == nil {
		t.Fatal("no addition was refused at the size limit")
	}
	wantContains(t, refused.Done, "objects")
	had := vmNamesOf(c)
	c.Close()
	again := newCtlAt(t, sc(), dir, "h", clk.now)
	if got := vmNamesOf(again); len(got) != len(had) {
		t.Errorf("after a restart the VMs are %v; they were %v", got, had)
	}
}

// Add VM says which of its two saves failed: the VM is in the scenario's
// state file, and Activity's record of adding it in its own.
func TestAddVMSaysWhatCouldNotBeSaved(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("requires /dev/full")
	}
	for _, tc := range []struct {
		name, tmp string
		survives  bool
		want, not string
	}{
		{"the VM", "console.json.previous", false, "The new VM could not be saved", "Activity's record"},
		{"Activity's record", "life.json.tmp", true, "Activity's record of it could not be saved", "will be gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := &clock{t: monday9}
			c := newCtlAt(t, lively(t), dir, "h", clk.now)
			startActivity(t, c)
			if filepath.Base(c.statePath()) != "console.json" {
				t.Fatalf("the state file is %s", c.statePath())
			}
			before := len(vmNamesOf(c))
			// the state file is written under a random name, so its save is
			// made to fail where it keeps the previous generation
			tmp := filepath.Join(dir, tc.tmp)
			if tc.tmp == "console.json.previous" {
				obstructPreviousState(t, dir)
			} else if err := os.Symlink("/dev/full", tmp); err != nil {
				t.Fatal(err)
			}
			out, err := c.ActivityDoNow(c.applied().topo.Clusters()[0].Key, life.Adds, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(vmNamesOf(c)) != before+1 {
				t.Fatalf("no VM was added: %+v", out)
			}
			if out.Tone != "warn" || !strings.Contains(out.Done, tc.want) || strings.Contains(out.Done, tc.not) {
				t.Errorf("the outcome does not say what was not saved: %+v", out)
			}
			if err := os.Remove(tmp); err != nil {
				t.Fatal(err)
			}
			// a restart without another save: closing saves only Activity's own file
			c.mu.Lock()
			c.lifeDirty = false
			c.mu.Unlock()
			c.Close()
			again := newCtlAt(t, lively(t), dir, "h", clk.now)
			if got := len(vmNamesOf(again)) == before+1; got != tc.survives {
				t.Errorf("the VM surviving a restart is %v, and the outcome said %q", got, out.Done)
			}
		})
	}
}

// A pause puts off when a VM Activity powered off comes back on, and a
// restart right after the pause keeps it put off.
func TestARecoveryPutOffByAPauseStaysPutOffAcrossARestart(t *testing.T) {
	for _, how := range []string{"resume", "tick"} {
		t.Run(how, func(t *testing.T) {
			dir := t.TempDir()
			clk := &clock{t: monday9}
			c := newCtlAt(t, lively(t), dir, "h", clk.now)
			startActivity(t, c)
			if _, err := c.ActivityDoNow(c.applied().topo.Clusters()[0].Key, life.Power, true); err != nil {
				t.Fatal(err)
			}
			if len(c.life.State.Off) != 1 {
				t.Fatalf("%d VMs are off, want 1", len(c.life.State.Off))
			}
			was := c.life.State.Off[0].On
			// the clock's next step saves what was done
			c.mu.Lock()
			c.lifeSaved = time.Time{}
			c.mu.Unlock()
			c.lifeStep()
			if c.lifeDirty {
				t.Fatal("the power-off was not saved")
			}
			c.SetPaused(true)
			clk.add(3 * time.Hour) // past the original recovery time
			if how == "tick" {
				// the clock's own step while paused
				c.mu.Lock()
				c.lifeSaved = time.Time{}
				c.mu.Unlock()
				c.lifeStep()
			} else {
				c.SetPaused(false)
			}
			if got := c.life.State.Off[0].On; got != was+180 {
				t.Fatalf("the pause moved the recovery from %d to %d", was, got)
			}
			c.Close()
			again := newCtlAt(t, lively(t), dir, "h", clk.now)
			if len(again.life.State.Off) != 1 || again.life.State.Off[0].On != was+180 {
				t.Errorf("after a restart the recovery is %+v, want one at %d", again.life.State.Off, was+180)
			}
		})
	}
}

// Removing a host deletes the highest generated VM, not a higher-numbered
// one Activity added, and the preview does not say otherwise.
func TestRemoveHostPreviewDoesNotCallAKeptVMDeleted(t *testing.T) {
	sc := small(t) // four hosts with one VM each
	sc.Clusters = []scenario.ClusterOverride{{Key: "dc-01/cluster-01", AddedVMs: []int{10}}}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	c := newCtl(t, sc, "", "t")
	q := map[string]string{"cluster": "dc-01/cluster-01"}
	before := vmNamesOf(c)
	remove := preview(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx04"}})
	wantContains(t, remove, "from 5 to 4 VMs")
	wantContains(t, remove, "1 VM as deleted")
	if strings.Contains(remove, "highest-numbered") {
		t.Errorf("the preview says the highest-numbered VM goes:\n%s", remove)
	}
	wantContains(t, remove, "The VMs Activity added stay")
	must(t, c, "remove-hosts", q, map[string]any{"pick": []string{"esx04"}})
	after := vmNamesOf(c)
	gone := map[string]bool{}
	for _, n := range before {
		gone[n] = true
	}
	for _, n := range after {
		delete(gone, n)
	}
	if len(after) != 4 || len(gone) != 1 {
		t.Fatalf("removing the host left %v of %v", after, before)
	}
	for n := range gone {
		if strings.HasSuffix(n, "10") {
			t.Errorf("VM 10 was deleted: %s", n)
		}
	}
}
