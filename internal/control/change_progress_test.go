package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// slowBuild makes every build after it wait until release is called, and
// says on the returned channel when one has started. release(err) fails the
// waiting build with err, or lets it carry on when err is nil.
func slowBuild(t *testing.T) (started <-chan struct{}, release func(error)) {
	t.Helper()
	in := make(chan struct{}, 4)
	out := make(chan error, 4)
	buildHook = func() error {
		in <- struct{}{}
		return <-out
	}
	t.Cleanup(func() { buildHook = nil })
	return in, func(err error) { out <- err }
}

// startChange presses "add hosts" in the background and waits until its
// build has started. The answer arrives on the returned channel.
func startChange(t *testing.T, c *Controller, started <-chan struct{}) <-chan *RunResult {
	t.Helper()
	form, err := c.TaskForm("add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, Caller{})
	if err != nil {
		t.Fatal(err)
	}
	form.Values["n"] = 1
	raw := params(t, form.Values)
	done := make(chan *RunResult, 1)
	go func() {
		r, err := c.TaskSubmit("first", "add-hosts", raw, nil, true, Caller{})
		if err != nil {
			r = &RunResult{Errors: map[string]string{"_": err.Error()}}
		}
		done <- r
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the change never started building")
	}
	return done
}

func waitResult(t *testing.T, done <-chan *RunResult) *RunResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("the change never finished")
	}
	return nil
}

// Issue 116: the console answers at normal speed while a change builds a
// new vCenter, says what is being done, and a second change is refused, not
// queued behind it.
func TestConsoleAnswersDuringAChange(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	built := c.Home()
	if built.Change != nil {
		t.Fatal("a change is said to be in progress before any was made")
	}
	started, release := slowBuild(t)
	done := startChange(t, c, started)

	t0 := time.Now()
	home := c.Home()
	if took := time.Since(t0); took > 200*time.Millisecond {
		t.Errorf("Home took %s while a change was being built", took)
	}
	if home.Change == nil || home.Change.What != "Add 1 host to cluster-01" || home.Change.Started.IsZero() {
		t.Fatalf("Home does not say what is being changed: %+v", home.Change)
	}
	if home.Counts.Hosts != 4 {
		t.Errorf("Home shows %d hosts before the change is made", home.Counts.Hosts)
	}
	for name, read := range map[string]func(){
		"clusters": func() { c.Clusters() },
		"history":  func() { c.History() },
		"form":     func() { _, _ = c.TaskForm("add-cluster", nil, Caller{}) },
	} {
		t0 := time.Now()
		read()
		if took := time.Since(t0); took > 200*time.Millisecond {
			t.Errorf("%s took %s while a change was being built", name, took)
		}
	}

	// a second change, from a form, by name, or straight from the API
	t0 = time.Now()
	r := do(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 2})
	if time.Since(t0) > 200*time.Millisecond {
		t.Error("the second change waited for the first")
	}
	if r.Outcome != nil || !strings.Contains(r.Errors["_"], "Another change is being made (add 1 host to cluster-01") {
		t.Fatalf("a second change was not refused: %+v", r)
	}
	form, _ := c.TaskForm("idle", nil, Caller{})
	form.Values["idle"] = "1 hour"
	r, err := c.TaskSubmit("second", "idle", params(t, form.Values), nil, false, Caller{})
	if err != nil || r.Errors["_"] == "" {
		t.Fatalf("a second submission was not refused: %+v %v", r, err)
	}
	if _, err := c.RemoveCluster("dc-01/cluster-01"); err == nil || !strings.Contains(err.Error(), "Another change is being made") {
		t.Fatalf("removing a cluster during a change: %v", err)
	}
	if c.Home().Failure != nil {
		t.Error("a refused change was reported as a failed one")
	}

	release(nil)
	r = waitResult(t, done)
	if r.Outcome == nil {
		t.Fatalf("the first change was not made: %+v", r)
	}
	home = c.Home()
	if home.Change != nil || home.Counts.Hosts != 5 {
		t.Fatalf("after the change: %+v, %d hosts", home.Change, home.Counts.Hosts)
	}
	if strings.Count(history(c), "1 host added to cluster-01") != 1 {
		t.Errorf("history:\n%s", history(c))
	}
	// once it is finished, changes are made again
	buildHook = nil
	must(t, c, "add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, map[string]any{"n": 1})
}

// A scheduled change that comes due while another change is being built
// waits for it, then runs once.
func TestScheduledChangeDueDuringAChangeRunsOnceAfter(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	started, release := slowBuild(t)
	at := time.Now().Add(300 * time.Millisecond)
	form, _ := c.TaskForm("add-hosts", map[string]string{"cluster": "dc-01/cluster-01"}, Caller{})
	form.Values["n"] = 2
	r, err := c.TaskRun("add-hosts", params(t, form.Values), &at, false, Caller{})
	if err != nil || r.Scheduled == nil {
		t.Fatalf("%+v %v", r, err)
	}
	done := startChange(t, c, started)
	time.Sleep(time.Until(at) + 300*time.Millisecond)
	home := c.Home()
	if len(home.Scheduled) != 1 || !home.Scheduled[0].Due {
		t.Fatalf("the scheduled change is not shown as due and waiting: %+v", home.Scheduled)
	}
	if _, err := c.ScheduledNow(home.Scheduled[0].ID); err == nil {
		t.Error("Do it now was not refused during a change")
	}
	release(nil)
	if r := waitResult(t, done); r.Outcome == nil {
		t.Fatalf("the first change was not made: %+v", r)
	}
	// the scheduled change builds too
	select {
	case <-started:
		release(nil)
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduled change did not run after the change")
	}
	deadline := time.Now().Add(20 * time.Second)
	for len(c.Home().Scheduled) != 0 || c.Home().Change != nil {
		if time.Now().After(deadline) {
			t.Fatal("the scheduled change did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cl, _ := c.Cluster("dc-01/cluster-01"); len(cl.Hosts) != 7 {
		t.Errorf("cluster-01 has %d hosts, want 4 + 1 + 2", len(cl.Hosts))
	}
	if n := strings.Count(history(c), "2 hosts added to cluster-01"); n != 1 {
		t.Errorf("the scheduled change ran %d times:\n%s", n, history(c))
	}
	select {
	case <-started:
		t.Fatal("a third build started")
	case <-time.After(300 * time.Millisecond):
	}
}

// A build that fails leaves the running vCenter and the saved state as
// they were, and says why.
func TestFailedBuildLeavesStateUntouched(t *testing.T) {
	dir := t.TempDir()
	c := newCtl(t, small(t), dir, "t")
	before := c.applied()
	saved, err := os.ReadFile(filepath.Join(dir, "console.json"))
	if err != nil {
		t.Fatal(err)
	}
	reg := c.reg
	started, release := slowBuild(t)
	done := startChange(t, c, started)
	release(errors.New("out of memory while building"))
	r := waitResult(t, done)
	if r.Outcome != nil || !r.Failed {
		t.Fatalf("a failed build was reported as %+v", r)
	}
	if c.applied() != before || c.reg != reg {
		t.Error("a failed build changed the running vCenter")
	}
	now, _ := os.ReadFile(filepath.Join(dir, "console.json"))
	var a, b struct {
		Scenario, Registry any
		Version            int
	}
	if json.Unmarshal(saved, &a) != nil || json.Unmarshal(now, &b) != nil || a.Version == 0 {
		t.Fatal("the saved state could not be read")
	}
	if !reflect.DeepEqual(a, b) {
		t.Error("a failed build changed the saved scenario, identities or version")
	}
	home := c.Home()
	if home.Change != nil {
		t.Error("the change is still said to be in progress")
	}
	if home.Failure == nil || !strings.Contains(home.Failure.Why, "Out of memory while building") {
		t.Fatalf("the failure does not say why: %+v", home.Failure)
	}
}

// A change whose vCenter moved on while it was built (here a VM Activity
// added) is not swapped in over what moved.
func TestChangeIsNotAppliedOverAMovedVersion(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	started, release := slowBuild(t)
	done := startChange(t, c, started)
	c.mu.Lock()
	c.recordVM("dc-01/cluster-01", 90, true)
	moved := c.applied()
	c.mu.Unlock()
	release(nil)
	r := waitResult(t, done)
	if r.Outcome != nil {
		t.Fatal("a change was swapped in over a vCenter that had moved on")
	}
	if c.applied() != moved {
		t.Error("what moved was undone")
	}
	if f := c.Home().Failure; f == nil || !strings.Contains(f.Why, "changed while the new one was being built") {
		t.Fatalf("failure %+v", f)
	}
}

// Stopping the simulator during a change keeps what was saved before it.
func TestStopDuringAChangeKeepsTheSavedState(t *testing.T) {
	dir := t.TempDir()
	c := newCtl(t, small(t), dir, "t")
	saved, _ := os.ReadFile(filepath.Join(dir, "console.json"))
	started, release := slowBuild(t)
	done := startChange(t, c, started)
	c.Close()
	release(nil)
	if r := waitResult(t, done); r.Outcome != nil {
		t.Fatal("a change finished after the simulator was stopped")
	}
	now, _ := os.ReadFile(filepath.Join(dir, "console.json"))
	if !bytes.Equal(saved, now) {
		t.Error("the saved state changed after the simulator was stopped")
	}
}

// Review of PR 133: a timed fault that runs out while a change is being
// built stops at once, and is cleared when the build ends, even a failed one.
func TestTimedFaultEndsDuringAChange(t *testing.T) {
	ck := &clock{t: time.Date(2026, 11, 12, 14, 0, 0, 0, time.UTC)}
	c := newCtlAt(t, small(t), "", "t", ck.now)
	must(t, c, "fault", map[string]string{"preset": "perfdown"}, map[string]any{"until": "15m"})
	cl := c.applied().topo.Clusters()[0]
	if cl.PrimaryOnline() {
		t.Fatal("the performance service was not switched off")
	}
	started, release := slowBuild(t)
	done := startChange(t, c, started)
	ck.add(16 * time.Minute)
	// what the expiry timer does
	c.mu.Lock()
	c.sweep()
	c.mu.Unlock()
	if !cl.PrimaryOnline() {
		t.Error("the performance service stayed off after its time, during a change")
	}
	release(errors.New("the build failed"))
	waitResult(t, done)
	if n := len(c.applied().sc.Conditions); n != 0 {
		t.Errorf("%d conditions still listed after the build ended", n)
	}
	wantContains(t, history(c), "A fault turned itself off.")
}

// Review of PR 133: a tool's license marker set during a build is kept only
// when the change left the marker alone; when both changed it, the change
// is refused and the tool's marker stays.
func TestLicenseMarkerSetDuringAChange(t *testing.T) {
	for _, both := range []bool{false, true} {
		c := newCtl(t, small(t), "", "t")
		started, release := slowBuild(t)
		next := clone(c.applied().sc)
		next.Defaults.Hosts++
		if both {
			next.Licensing.Manager = &scenario.LicenseManager{Identity: "from-the-document", URL: "https://ops-a.test"}
		}
		errs := make(chan error, 1)
		go func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			_, err := c.applyScenario(next, false)
			errs <- err
		}()
		<-started
		c.mu.Lock()
		tool := clone(c.applied().sc)
		tool.Licensing.Manager = &scenario.LicenseManager{Identity: "from-a-tool", URL: "https://ops-b.test"}
		r := c.applied()
		c.cur.Store(&running{version: r.version, at: r.at, sc: tool, topo: r.topo, sim: r.sim})
		c.mu.Unlock()
		release(nil)
		err := <-errs
		got := c.applied().sc.Licensing.Manager
		if got == nil || got.Identity != "from-a-tool" {
			t.Errorf("both=%v: the tool's marker was not kept: %+v", both, got)
		}
		if both && err == nil {
			t.Error("a change that set the marker was applied over the one a tool set meanwhile")
		}
		if !both && (err != nil || c.applied().sc.Defaults.Hosts != next.Defaults.Hosts) {
			t.Errorf("a change that left the marker alone was not made: %v", err)
		}
		buildHook = nil
	}
}

// Review of PR 133: Activity's limits cannot be changed while a change is
// built, since the swap sets them from the new inventory.
func TestActivityLimitsRefusedDuringAChange(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	started, release := slowBuild(t)
	done := startChange(t, c, started)
	_, err := c.ActivityLimits(0, 99)
	release(nil)
	waitResult(t, done)
	if err == nil || !strings.Contains(err.Error(), "Another change is being made") {
		t.Fatalf("limits changed during a change: %v", err)
	}
}
