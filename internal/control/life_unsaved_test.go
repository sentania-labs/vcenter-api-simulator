package control

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func saysActivityUnsaved(c *Controller) bool {
	for _, a := range c.Home().Attention {
		if a.T == "Activity could not be saved" {
			return true
		}
	}
	return false
}

// Stopping Activity when its state cannot be written is not reported as
// plainly done: the outcome and Home both say it is unsaved, because a
// restart would start Activity again, and Home says so until a save works.
func TestStoppingActivityThatCannotBeSavedSaysSo(t *testing.T) {
	// A full device gives the same ENOSPC write failure as an exhausted volume.
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("requires /dev/full")
	}
	dir := t.TempDir()
	clk := &clock{t: monday9}
	c := newCtlAt(t, lively(t), dir, "h", clk.now)
	startActivity(t, c)
	if saysActivityUnsaved(c) {
		t.Fatal("Home says Activity is unsaved after it was saved")
	}
	tmp := filepath.Join(dir, "life.json.tmp")
	if err := os.Symlink("/dev/full", tmp); err != nil {
		t.Fatal(err)
	}
	out, err := c.ActivityStop(true)
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, out.Done, "**Stopped.**")
	if out.Tone != "warn" || !strings.Contains(out.Done, "could not be saved") {
		t.Errorf("the outcome does not say the stop is unsaved: %+v", out)
	}
	if !saysActivityUnsaved(c) {
		t.Errorf("Home does not say Activity is unsaved: %+v", c.Home().Attention)
	}
	if c.unsaved != "" {
		t.Errorf("the state file was saved, yet it is called unsaved: %s", c.unsaved)
	}
	// once there is room the next save clears it, and the stop survives a restart
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.saveLife(true)
	c.mu.Unlock()
	if saysActivityUnsaved(c) {
		t.Error("Home still says Activity is unsaved after a save succeeded")
	}
	c.Close()
	again := newCtlAt(t, lively(t), dir, "h", clk.now)
	if again.life.Settings.Running {
		t.Error("Activity is running again after a restart")
	}
}
