package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sentania/vcenter-api-simulator/internal/scenario"
)

// A data directory keeps serving one vCenter release, whatever the default of
// the binary that opens it. The record is the vcenterVersion of the scenario
// saved in console.json: a scenario that names no version is given the recorded
// one, so only a version somebody sets moves it.

// unrecordedRelease is what a data directory with no record serves: the
// default of every release that did not write one.
const unrecordedRelease = "9.1.1"

// recordedRelease is the vCenter version for a scenario that names none. st is
// the saved state, nil when there is none.
func recordedRelease(dataDir, statePath string, st *persisted) (scenario.Version, error) {
	old := scenario.Version{Preset: unrecordedRelease}
	if st == nil {
		// console.json was removed: the generation before it still says
		var err error
		if st, err = loadState(statePath + ".previous"); err != nil {
			return old, err
		}
	}
	if st != nil {
		var saved struct {
			VCenter scenario.Version `json:"vcenterVersion"`
		}
		if len(st.Scenario) > 0 {
			if err := json.Unmarshal(st.Scenario, &saved); err != nil {
				return old, fmt.Errorf("control: %s: %w", statePath, err)
			}
		}
		if saved.VCenter != (scenario.Version{}) {
			return saved.VCenter, nil
		}
		return old, nil
	}
	// older releases kept only the registry
	switch _, err := os.Stat(filepath.Join(dataDir, "registry.json")); {
	case err == nil:
		return old, nil
	case !errors.Is(err, os.ErrNotExist):
		return old, err
	}
	// a new data directory: the current default, recorded by the first save
	v, err := (&scenario.Scenario{}).VCenterVersion()
	return scenario.Version{Preset: v.Preset}, err
}

// keepRelease gives sc the version v when it names none.
func keepRelease(sc *scenario.Scenario, v scenario.Version) {
	if sc.VCenter == (scenario.Version{}) {
		sc.VCenter = v
	}
}
