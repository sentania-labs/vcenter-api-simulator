package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/registry"
	"github.com/sentania/vcenter-api-simulator/internal/scenario"
	"github.com/sentania/vcenter-api-simulator/internal/sim"
)

// drainGrace is how long the replaced vCenter keeps answering requests that
// were already in flight at the swap.
var drainGrace = 30 * time.Second

// Failure is a change that was not made. It stays on every screen until it
// is hidden or tried again, and carries the change's own values so that
// "Try again" can reopen it filled in.
type Failure struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
	Why  string    `json:"why"`
	Fix  string    `json:"fix"`
	// Kind and Params are the task that failed. Passwords and keys are
	// left out of Params.
	Kind   string          `json:"kind"`
	Params json.RawMessage `json:"params"`
	// Route is the task screen to reopen.
	Route string `json:"route"`
}

// changeRun is a change whose new vCenter is being built.
type changeRun struct {
	What    string
	Started time.Time
}

// errBusy is a change refused because another one is being made. It is
// not a change that failed: nothing was tried.
type errBusy struct{ *Invalid }

func (e *errBusy) Unwrap() error { return e.Invalid }

// busy refuses a change while another is being made, in words that say
// which and since when; nil when no change is being made. c.mu is held.
func (c *Controller) busy() error {
	ch := c.changing
	if ch == nil {
		return nil
	}
	return &errBusy{&Invalid{fmt.Sprintf("Another change is being made (%s, started %s), so this one was not made. Wait until it is finished, then try again.", lower1(ch.What), agoText(c.now().Sub(ch.Started)))}}
}

// agoText says how long ago something started, in whole seconds or minutes.
func agoText(d time.Duration) string {
	switch s := int(d.Seconds()); {
	case s < 2:
		return "just now"
	case s < 120:
		return fmt.Sprintf("%d seconds ago", s)
	default:
		return fmt.Sprintf("%d minutes ago", s/60)
	}
}

// isBusy reports whether err is a change refused by busy.
func isBusy(err error) bool {
	var b *errBusy
	return errors.As(err, &b)
}

// applyScenario makes next the served scenario. A change to clusters, hosts,
// storage or versions builds a new vCenter beside the running one and swaps
// them, which ends the sessions of connected tools; a change to slowness and
// faults alone swaps the knobs in place. On error nothing has changed.
//
// c.mu is held, and is held again on return, but not while a new vCenter is
// built: the console, Activity's settings and everything that only reads stay
// usable. For that time the change is in progress (c.changing): every other
// change is refused (busy), Activity's clock waits and catches up after, a
// scheduled change that comes due runs after it, and tools cannot resize VMs.
// The swap happens only if the running vCenter is still the one the change
// was planned against.
func (c *Controller) applyScenario(next *scenario.Scenario, freshRegistry bool) (rebuilt bool, err error) {
	if err := c.busy(); err != nil {
		return false, err
	}
	old := c.applied()
	next = clone(next)
	dropVanishedHostVersions(next)
	if err := clone(next).Validate(); err != nil {
		return false, &Invalid{err.Error()}
	}
	if err := fitsConfig(old.sc, next); err != nil {
		return false, err
	}
	if !freshRegistry && topologyForm(old.sc) == topologyForm(next) {
		nr := &running{version: old.version, at: old.at, sc: next, topo: old.topo, sim: old.sim}
		old.sim.Env.Knobs.Set(next.Faults, next.Latency)
		old.sim.Env.Knobs.SetConditions(next.Conditions)
		old.sim.SetLicensing(next.Licensing)
		c.cur.Store(nr)
		c.syncConditions(nr)
		c.armExpiry()
		c.save()
		return false, nil
	}
	resumeVMResizes := old.sim.PauseVMResizes()
	defer func() { resumeVMResizes(rebuilt) }()
	if !freshRegistry && next.Seed == old.sc.Seed {
		c.keepVMSizes(old)
		saved := c.applied()
		if saved != old {
			carryResizedVMSizes(next, old.sc, saved.sc)
			old = saved
		}
	}
	if !freshRegistry && !inPlaceOff && c.inPlaceOK {
		if e, ok := inPlaceEdit(old.sc, next); ok {
			return c.applyInPlace(old, next, e)
		}
	}
	return c.rebuild(old, next, freshRegistry)
}

// rebuild builds next as a new vCenter beside the running one, old, and
// swaps them; see applyScenario. c.mu is held, and VM resizes are held back.
func (c *Controller) rebuild(old *running, next *scenario.Scenario, freshRegistry bool) (rebuilt bool, err error) {
	return c.rebuildFrom(old, next, freshRegistry, nil)
}

// origin is what a rebuild carries over from the vCenter it replaces, read
// from it before anything changed it.
type origin struct {
	// counter is the highest reference the vCenter had handed out
	counter int64
	// live is what Activity had done to it; high, the highest VM number
	// each cluster had used; vms, how many VMs it had
	live sim.Live
	high map[string]int
	vms  int
}

// originOf reads r's origin.
func originOf(r *running) *origin {
	o := &origin{counter: r.sim.Counter(), live: r.sim.Life().Snapshot(), high: map[string]int{}}
	for _, cl := range r.topo.Clusters() {
		o.high[cl.Key] = cl.VMHigh
	}
	_, _, o.vms, _ = r.topo.Counts()
	return o
}

// rebuildFrom is rebuild, carrying over from was, or from the running
// vCenter when was is nil: an edit made in place that failed part way
// rebuilds from what the vCenter was before it began.
func (c *Controller) rebuildFrom(old *running, next *scenario.Scenario, freshRegistry bool, was *origin) (rebuilt bool, err error) {
	fresh := freshRegistry || next.Seed != old.sc.Seed
	counter := old.sim.Counter()
	if was != nil {
		counter = was.counter
	}
	var newReg *registry.Registry
	if fresh {
		newReg = registry.InMemory(next.Seed)
	} else {
		newReg = c.reg.Clone()
		// what is new takes references above every one the running vCenter
		// handed out, as it does when it is added in place
		newReg.RaiseMorefHigh(counter)
	}

	what := c.applying
	if what == "" {
		what = "A change to the environment"
	}
	c.changing = &changeRun{What: what, Started: c.now()}
	c.mu.Unlock()
	nr, took, err := c.build(next, newReg, old.version+1)
	c.mu.Lock()
	c.changing = nil
	// what fell due while it was built is done now, after it, each once:
	// faults that ran out are cleared, then scheduled changes run
	defer func() {
		c.sweep()
		c.runDueLater()
	}()
	if err != nil {
		return false, err
	}
	c.buildMs = took.Milliseconds()
	if c.stopping.Load() {
		nr.sim.Close()
		return false, errors.New("the simulator was stopped before the change was finished")
	}
	cur := c.applied()
	if cur != old {
		// only a tool's license marker can move while a change is built
		// (Activity waits, resizes are held back, other changes are
		// refused); anything else would be undone by the swap
		if !onlyLicenseMarkerMoved(old.sc, cur.sc) {
			nr.sim.Close()
			return false, errors.New("the environment changed while the new one was being built, so it was not swapped in")
		}
		// the tool's marker is kept when this change left the marker alone;
		// when both changed it, neither silently wins over the other
		if !sim.SameLicenseManager(next.Licensing.Manager, old.sc.Licensing.Manager) {
			nr.sim.Close()
			return false, errors.New("a tool changed the license marker while the new environment was being built, and this change sets the marker too, so it was not swapped in")
		}
		next.Licensing.Manager = cur.sc.Licensing.Manager
		nr.sim.SetLicensing(next.Licensing)
	}
	dropUnusedVMSizes(nr)
	c.reg = newReg
	if was == nil && !fresh {
		was = originOf(cur)
	}
	c.carryLife(was, nr, fresh)
	c.cur.Store(nr)
	c.syncConditions(nr)
	c.armExpiry()
	c.drain(cur.sim)
	c.save()
	// at once: what is saved must never be what was done to the old vCenter
	c.saveLife(true)
	return true, nil
}

// onlyLicenseMarkerMoved reports whether was and now differ in the license
// marker a tool set, and in nothing else.
func onlyLicenseMarkerMoved(was, now *scenario.Scenario) bool {
	a, b := Strip(was), Strip(now)
	b.Licensing.Manager = a.Licensing.Manager
	return configJSON(a) == configJSON(b)
}

// ChangeView is the change being made, for Home and every screen's bar.
type ChangeView struct {
	What    string    `json:"what"`
	Started time.Time `json:"started"`
	// LastBuildMs is how long the last build of a vCenter took, a guide to
	// how long this one will.
	LastBuildMs int64 `json:"lastBuildMs"`
}

// changeView is the change in progress, or nil. c.mu is held.
func (c *Controller) changeView() *ChangeView {
	if c.changing == nil {
		return nil
	}
	return &ChangeView{What: c.changing.What, Started: c.changing.Started, LastBuildMs: c.buildMs}
}

// save writes the state file. A change that is already live is not undone
// or called a failure because it could not be saved: Home says that the
// state is unsaved until a later save succeeds.
func (c *Controller) save() {
	if c.stopping.Load() {
		return
	}
	if err := c.persist(); err != nil {
		c.unsaved = err.Error()
		log.Printf("control: state not saved; continuing to serve in memory, changes may be lost on restart; free space or enlarge the data volume: %v", err)
		return
	}
	c.unsaved = ""
}

// whyFailed turns an apply error into the two sentences of the failure bar:
// why it failed and what to do.
func whyFailed(err error) (why, fix string) {
	msg := err.Error()
	if errors.Is(err, errNotRestored) {
		return upper1(strings.TrimSuffix(msg, ".")) + ".", "Restart the simulator. It starts from what was saved, which is the environment as it was before this change."
	}
	switch {
	case strings.Contains(msg, "FileFault") || strings.Contains(msg, "no space") || strings.Contains(msg, "quota"):
		return "The machine that runs the simulator is out of disk space.", "Nothing was changed. Free some space there, then try again."
	}
	msg = strings.TrimPrefix(msg, "scenario: ")
	return upper1(strings.TrimSuffix(msg, ".")) + ".", "Nothing was changed. Check the values, then try again."
}

const historyLimit = 500

// addHistory appends one line to the history. c.mu is held, or the caller is New.
func (c *Controller) addHistory(text string) {
	entry := TimelineEntry{At: c.now(), Text: text}
	if len(c.timeline) == historyLimit {
		copy(c.timeline, c.timeline[1:])
		c.timeline[historyLimit-1] = entry
		return
	}
	c.timeline = append(c.timeline, entry)
}

// SetPaused stops (true) or resumes (false) the simulated vCenter: while
// paused every connection is dropped, so a collection fails instead of
// reading empty data. Nothing is lost.
func (c *Controller) SetPaused(p bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !p && c.broken {
		// what it would serve is part changed; a restart builds what was saved
		return
	}
	if c.paused.Swap(p) == p {
		return
	}
	if p {
		c.pausedAt = c.now()
		c.addHistory("Simulator paused.")
	} else {
		if c.life != nil {
			// nothing is caught up for the time the simulator was paused
			// what the pause put off is saved, or a restart brings it back early
			if c.life.Skip(c.now()) {
				c.lifeDirty = true
			}
		}
		c.addHistory("Simulator resumed.")
	}
	c.save()
	c.saveLife(true)
}

// Paused reports whether the API is paused.
func (c *Controller) Paused() bool { return c.paused.Load() }

// DismissFailure hides the failure bar.
func (c *Controller) DismissFailure() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failure = nil
}

// fail records a change that was not made. c.mu is held.
func (c *Controller) fail(text string, err error, kind string, params json.RawMessage, route string) {
	why, fix := whyFailed(err)
	c.failure = &Failure{At: c.now(), What: fmt.Sprintf("The change %q was not made.", text), Why: why, Fix: fix,
		Kind: kind, Params: scrub(kind, params), Route: route}
	c.addHistory(fmt.Sprintf("Failed: %s. %s Nothing was changed.", lower1(text), why))
	c.save()
}

// plainParams lists, by task kind, the values named like a secret that are
// not one and so are kept for "Try again". Every other task loses them all.
var plainParams = map[string]string{"replace-everything": "key"}

// scrub removes passwords and private keys from a task's values before they
// are kept for "Try again".
func scrub(kind string, params json.RawMessage) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(params, &m) != nil {
		return json.RawMessage("{}")
	}
	// a configuration document is the user's draft: it may hold anything
	// pasted into it, so it is not kept
	for _, k := range []string{"pw", "pw2", "cur", "key", "crt", "yaml"} {
		if plainParams[kind] != k {
			delete(m, k)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// inPlaceOff makes every change rebuild the vCenter, as before there was an
// in-place path; for tests that compare the two.
var inPlaceOff bool
