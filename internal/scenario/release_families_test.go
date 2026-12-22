package scenario

import (
	"strings"
	"testing"
)

// A fault, a delay or a condition may name an entity family only when the
// release the scenario serves has it.
func TestFamilyValidationFollowsRelease(t *testing.T) {
	const family = "object-store-vsan-cluster"
	uses := map[string]func(*Scenario){
		"fault": func(s *Scenario) { s.Faults = []Fault{{Family: family, Fault: FaultSystemError}} },
		"latency": func(s *Scenario) {
			s.Latency.Families = map[string]Delay{family: {FixedMs: 1}}
		},
		"condition": func(s *Scenario) {
			s.Conditions = []Condition{{Kind: CondError, Which: WhichOne, Family: family}}
		},
	}
	// "" is a scenario that names no preset
	for preset, want := range map[string]bool{"8.0u3": false, "9.0": false, "9.1.1": false, "9.1.2": true, "": true} {
		for name, use := range uses {
			s := Phase1("families")
			s.VCenter = Version{Preset: preset}
			use(s)
			err := s.Validate()
			if want && err != nil {
				t.Errorf("%q %s: %v", preset, name, err)
			}
			if !want && (err == nil || !strings.Contains(err.Error(), family)) {
				t.Errorf("%q %s: accepted a family the release does not have (%v)", preset, name, err)
			}
		}
	}
}
