package control

import (
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// Opt in: adding a cluster to 300 clusters of four hosts with a VM each
// (the 300-cluster row of docs/sizing.md), timed, with the process's peak
// resident memory while it is made (Linux). Set
// VCSIM_MEASURE_EDIT=rebuild to make it by a rebuild, as before.
func TestMeasureAddClusterAt300(t *testing.T) {
	mode := os.Getenv("VCSIM_MEASURE_EDIT")
	if mode == "" {
		t.Skip("set VCSIM_MEASURE_EDIT=inplace or rebuild to measure")
	}
	inPlaceOff = mode == "rebuild"
	defer func() { inPlaceOff = false }()
	s := scenario.Phase1("measure")
	s.Auth.Users = []scenario.User{{Name: "administrator@vsphere.local", Password: "first-password"}}
	s.Datacenters[0].Clusters = 300
	s.Defaults.Hosts = 4
	s.Defaults.VMs.PerHost = scenario.IntPtr(1)
	s.Vary, s.Clusters = scenario.Vary{}, nil
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: monday9}
	start := time.Now()
	c := newCtlAt(t, s, "", "h", clk.now)
	t.Logf("built 300 clusters in %s", time.Since(start))
	runtime.GC()
	before := procStatus(t, "VmRSS")
	// the peak from here on
	if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0); err != nil {
		t.Logf("cannot reset the peak: %v", err)
	}
	was := c.applied().sim
	start = time.Now()
	must(t, c, "add-cluster", nil, map[string]any{"count": 1, "hosts": 4, "vms": 2})
	took := time.Since(start)
	t.Logf("%s: add-cluster took %s; resident %s before, peak %s during (in place: %v)", mode, took, before, procStatus(t, "VmHWM"), c.applied().sim == was)
}

func procStatus(t *testing.T, field string) string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "?"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, field+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, field+":"))
		}
	}
	return "?"
}
