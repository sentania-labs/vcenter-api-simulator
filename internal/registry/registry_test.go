package registry

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenRefusesDamagedRegistry(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		damage     func(map[string]any)
	}{
		{"missing_entries", "entries", func(d map[string]any) { delete(d, "entries") }},
		{"null_entries", "entries", func(d map[string]any) { d["entries"] = nil }},
		{"wrong_namespace", "namespace", func(d map[string]any) { d["namespace"] = Namespace("other").String() }},
		{"reused_next_serial", "serial", func(d map[string]any) { d["nextSerial"] = 2 }},
		{"duplicate_serial", "serial", func(d map[string]any) { d["entries"] = map[string]int{"a": 1, "b": 1} }},
		{"unknown_range_serial", "range", func(d map[string]any) { d["morefRanges"] = map[int]MorefRange{3: {Start: 10, End: 20}} }},
		{"backwards_range", "range", func(d map[string]any) { d["morefRanges"] = map[int]MorefRange{1: {Start: 20, End: 10}} }},
		{"wrong_high_water", "high", func(d map[string]any) { d["morefHigh"] = 15 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "registry.json")
			d := map[string]any{
				"version": Version, "seed": "example", "namespace": Namespace("example").String(),
				"nextSerial": 3, "entries": map[string]int{"a": 1, "b": 2},
				"morefRanges": map[int]MorefRange{1: {Start: 10, End: 20}}, "morefHigh": 20,
			}
			tc.damage(d)
			before, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, before, 0600); err != nil {
				t.Fatal(err)
			}
			r, err := Open(path, "example", false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("opened damaged registry: registry=%v error=%v", r != nil, err)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
				t.Fatalf("damaged registry changed: %v", err)
			}
		})
	}
}

func TestSerialsPersistAndNeverReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, err := Open(path, "seed-a", false)
	if err != nil {
		t.Fatal(err)
	}
	a, b := r.Serial("cluster/dc-01/cluster-01"), r.Serial("cluster/dc-01/cluster-02")
	if a != 1 || b != 2 || r.Serial("cluster/dc-01/cluster-01") != 1 {
		t.Fatalf("serials %d %d", a, b)
	}
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	// reopen: same serials, a new key gets the next serial even though
	// nothing in between was "removed" from the file
	r2, err := Open(path, "seed-a", false)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Serial("cluster/dc-01/cluster-02") != 2 || r2.Serial("cluster/dc-01/cluster-01") != 1 {
		t.Fatal("serials changed across reopen")
	}
	if r2.Serial("cluster/dc-01/cluster-03") != 3 {
		t.Fatal("new key did not get the next serial")
	}
	if r.UUID("vsan-cluster", 1) != r2.UUID("vsan-cluster", 1) {
		t.Fatal("identity changed across reopen")
	}
	if r.UUID("vsan-cluster", 1) == r.UUID("vsan-cluster", 2) || r.UUID("vsan-cluster", 1) == r.UUID("vsan-node", 1) {
		t.Fatal("identities alias")
	}
}

func TestSeedChangeRefusedUnlessRegenerate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, _ := Open(path, "seed-a", false)
	r.Serial("x")
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, "seed-b", false); !errors.Is(err, ErrSeedChanged) {
		t.Fatalf("got %v", err)
	}
	r2, err := Open(path, "seed-b", true)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Has("x") || r2.Serial("x") != 1 {
		t.Fatal("regenerate did not start over")
	}
	if r.UUID("k", 1) == r2.UUID("k", 1) {
		t.Fatal("regenerate kept the namespace")
	}
	// regenerate under the same seed starts the serials over too
	r2.Serial("y")
	if err := r2.Save(); err != nil {
		t.Fatal(err)
	}
	r3, err := Open(path, "seed-b", true)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Has("x") || r3.Has("y") || r3.Serial("z") != 1 {
		t.Fatal("regenerate with the same seed kept the registry")
	}
}

func TestSaveIsAtomicAndOnlyWhenDirty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "registry.json")
	r, _ := Open(path, "s", false)
	if !r.Dirty() {
		t.Fatal("a new registry is dirty")
	}
	if err := r.Save(); err != nil {
		t.Fatal(err)
	}
	if r.Dirty() {
		t.Fatal("still dirty after save")
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("temp file left behind")
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	m := InMemory("s")
	m.Serial("y")
	if err := m.Save(); err != nil {
		t.Fatal(err)
	}
}

func TestNamespaceIsSeedDerived(t *testing.T) {
	a, b := InMemory("seed"), InMemory("seed")
	if a.UUID("vcenter", 0) != b.UUID("vcenter", 0) || a.Sub("dc/cl") != b.Sub("dc/cl") {
		t.Fatal("same seed, different identities")
	}
	if a.Sub("dc/cl-01") == a.Sub("dc/cl-02") {
		t.Fatal("sub seeds alias")
	}
}

func TestCloneIsolatedAndRetireNeverReusesSerials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, _ := Open(path, "seed", false)
	r.Serial("cluster/dc-01/cluster-01")
	r.Serial("host/dc-01/cluster-01/esx01")
	r.Serial("vm/dc-01/cluster-01/vm001")
	r.Serial("cluster/dc-01/cluster-02")
	r.Serial("host/dc-01/cluster-02/esx01")
	r.Serial("cluster/dc-01/cluster-10")

	c := r.Clone()
	if n := c.Retire("dc-01/cluster-01"); n != 3 {
		t.Errorf("retired %d keys, want the cluster, its host and its VM", n)
	}
	if !r.Has("host/dc-01/cluster-01/esx01") {
		t.Error("retiring on a clone changed the original")
	}
	if c.Has("cluster/dc-01/cluster-02") == false || c.Has("cluster/dc-01/cluster-10") == false {
		t.Error("retire matched another cluster (cluster-10 shares a prefix with cluster-1)")
	}
	next := c.Serial("cluster/dc-01/cluster-01")
	if next != 7 {
		t.Errorf("a retired key got serial %d, want a fresh 7", next)
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	r2, _ := Open(path, "seed", false)
	if r2.Serial("cluster/dc-01/cluster-01") != 7 {
		t.Error("the clone's save did not become the registry")
	}
}

// overlapping is a registry as a build before v0.6.0 could leave it: VMs a
// and b reserve the same range, c is staggered by one against a, host h
// spans them all, and the mark stands above every range.
func overlapping(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"version": Version, "seed": "example", "namespace": Namespace("example").String(), "nextSerial": 5,
		"entries": map[string]int{"vm/a": 1, "vm/b": 2, "vm/c": 3, "host/h": 4},
		"morefRanges": map[int]MorefRange{
			1: {Start: 10, End: 12}, 2: {Start: 10, End: 12}, 3: {Start: 11, End: 13}, 4: {Start: 9, End: 19},
		},
		"morefHigh": 25,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOverlappingRangesLoadAndOnlyTheSameReferencesAreRepaired(t *testing.T) {
	for _, tc := range []struct {
		name      string
		built     map[int]bool
		keep, mov int
	}{
		{"the_built_one_keeps_its_range", map[int]bool{2: true, 3: true, 4: true}, 2, 1},
		{"neither_built_the_lower_serial_keeps_it", map[int]bool{}, 1, 2},
		{"both_built_the_lower_serial_keeps_it", map[int]bool{1: true, 2: true}, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Decode(overlapping(t), "example", false)
			if err != nil {
				t.Fatal(err)
			}
			if r.Dirty() {
				t.Fatal("loading marked the registry changed")
			}
			built := func(serial int) bool { return tc.built[serial] }
			if n, err := r.Repair(built); n != 1 || err != nil {
				t.Fatalf("repaired %d entries, want 1", n)
			}
			if moved, b := r.Repaired(); moved != 1 || b != map[bool]int{true: 1}[tc.built[tc.mov]] {
				t.Errorf("Repaired() = %d, %d", moved, b)
			}
			for serial, want := range map[int]MorefRange{
				tc.keep: {Start: 10, End: 12}, tc.mov: {Start: 25, End: 27}, 3: {Start: 11, End: 13}, 4: {Start: 9, End: 19},
			} {
				if got, _ := r.MorefRange(serial); got != want {
					t.Errorf("serial %d has %v, want %v", serial, got, want)
				}
			}
			if r.MorefHigh() != 27 || !r.Dirty() {
				t.Errorf("mark %d, changed %v", r.MorefHigh(), r.Dirty())
			}
			b, err := r.Encode()
			if err != nil {
				t.Fatal(err)
			}
			again, err := Decode(b, "example", false)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := again.Repair(built); n != 0 || err != nil || again.Dirty() {
				t.Errorf("a second repair moved %d entries", n)
			}
		})
	}
}

// A mark too high to give the colliding reservation a fresh range above it
// is damage: the registry is refused, not wrapped around.
func TestRepairRefusesAMarkWithNoRoom(t *testing.T) {
	var d map[string]any
	if err := json.Unmarshal(overlapping(t), &d); err != nil {
		t.Fatal(err)
	}
	d["morefHigh"] = int64(math.MaxInt64 - 1)
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Decode(b, "example", false)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.Repair(func(int) bool { return false }); err == nil || !strings.Contains(err.Error(), "high-water") {
		t.Fatalf("repaired %d entries past the largest reference: %v", n, err)
	}
	if r.Dirty() || r.MorefHigh() != math.MaxInt64-1 {
		t.Error("the refused registry was changed")
	}
	if got, _ := r.MorefRange(2); got != (MorefRange{Start: 10, End: 12}) {
		t.Errorf("the refused registry was changed: %v", got)
	}
}
