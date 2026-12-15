package scenario

import (
	"slices"
	"strings"
	"testing"
)

func TestMinHostsFor(t *testing.T) {
	for architecture, want := range map[string]int{"": 3, "esa": 3, "osa": 3, "none": 2} {
		if got := MinHostsFor(architecture); got != want {
			t.Errorf("MinHostsFor(%q) = %d, want %d", architecture, got, want)
		}
	}
}

const noVSANStorage = `
seed: no-vsan
datacenters:
  - name: dc
    clusters: 2
    nfs:
      - {name: shared, remoteHost: nfs.sim.invalid, remotePath: /shared, capacity: 4096, freeSpace: 4096}
      - {name: scoped, remoteHost: nfs.sim.invalid, remotePath: /scoped, capacity: 4096, freeSpace: 4096,
         clusters: [dc/cluster-01], inaccessibleHosts: [dc/cluster-01/esx01]}
    iscsi:
      - cluster: dc/cluster-01
        adapters: [{name: adapter, kind: software}]
        targets: [{name: target, address: iscsi.sim.invalid, iqn: iqn.2026-12.invalid.sim:target}]
        luns:
          - {name: lun, target: target, capacity: 4096, freeSpace: 4096, paths: [{adapter: adapter, state: active}]}
  - name: other
    clusters: 1
    nfs:
      - {name: shared, remoteHost: nfs.sim.invalid, remotePath: /shared, capacity: 8192, freeSpace: 8192}
      - {name: remote, remoteHost: nfs.sim.invalid, remotePath: /remote, capacity: 8192, freeSpace: 8192}
`

func TestDocumentLocatesInheritedNoVSANSettings(t *testing.T) {
	for _, tc := range []struct {
		name, settings, lineText, key, cluster string
	}{
		{"missing VM datastores", "defaults:\n  architecture: none\nclusters: [{key: dc/cluster-01, vmDatastores: [shared]}]\n",
			"  architecture: none", "defaults.architecture", "dc/cluster-02"},
		{"out of scope datastore", "defaults:\n  architecture: none\n  vmDatastores: [scoped]\n",
			"  vmDatastores: [scoped]", "defaults.vmDatastores[1]", "dc/cluster-02"},
		{"stats primary off", "defaults:\n  architecture: none\n  vmDatastores: [shared]\n  statsPrimary: false\n",
			"  statsPrimary: false", "defaults.statsPrimary", "dc/cluster-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := noVSANStorage + tc.settings
			line := strings.Count(text[:strings.Index(text, tc.lineText)], "\n") + 1
			wantProblem(t, text, line, tc.key, tc.cluster)
		})
	}
}

func TestNoVSANScenarioRules(t *testing.T) {
	const none = "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: [scoped, shared, lun]}]\n"
	for _, tc := range []struct {
		name, settings, problem string
	}{
		{"unknown architecture", "defaults: {architecture: unknown}", "architecture must be esa, osa or none"},
		{"missing list", "clusters: [{key: dc/cluster-01, architecture: none}]", "clusters[dc/cluster-01]: vmDatastores needs at least one"},
		{"empty list", "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: []}]", "vmDatastores needs at least one"},
		{"empty name", "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: ['']}]", "vmDatastores: \"\" is not"},
		{"ESA list", "defaults: {architecture: esa, vmDatastores: [shared]}", "vmDatastores is only for clusters without vSAN"},
		{"implicit ESA list", "clusters: [{key: dc/cluster-01, vmDatastores: [shared]}]", "vmDatastores is only for clusters without vSAN"},
		{"OSA list", "clusters: [{key: dc/cluster-01, architecture: osa, vmDatastores: []}]", "vmDatastores is only for clusters without vSAN"},
		{"unknown datastore", "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: [missing]}]", "clusters[dc/cluster-01]: vmDatastores: \"missing\""},
		{"out of NFS scope", "clusters: [{key: dc/cluster-02, architecture: none, vmDatastores: [scoped]}]", "clusters[dc/cluster-02]: vmDatastores: \"scoped\""},
		{"NFS in another datacenter", "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: [remote]}]", "clusters[dc/cluster-01]: vmDatastores: \"remote\""},
		{"LUN of another cluster", "clusters: [{key: dc/cluster-02, architecture: none, vmDatastores: [lun]}]", "clusters[dc/cluster-02]: vmDatastores: \"lun\""},
		{"defaults resolved per datacenter", "defaults: {architecture: none, vmDatastores: [shared], hosts: 2}", ""},
		{"datastore inherited only by no-vSAN clusters", "defaults: {architecture: none, vmDatastores: [shared]}\nclusters: [{key: dc/cluster-01, architecture: esa}]", ""},
		{"each cluster can provide its own list", "defaults: {architecture: none}\nclusters: [{key: dc/cluster-01, vmDatastores: [lun]}, {key: dc/cluster-02, architecture: osa}, {key: other/cluster-01, vmDatastores: [remote]}]", ""},
		{"missing inherited list", "defaults: {architecture: none}\nclusters: [{key: dc/cluster-01, vmDatastores: [shared]}]", "defaults.vmDatastores: For \"dc/cluster-02\", vmDatastores needs at least one"},
		{"unresolved inherited name", "defaults: {architecture: none, vmDatastores: [scoped]}", "defaults.vmDatastores: For \"dc/cluster-02\", vmDatastores: \"scoped\""},
		{"removed cluster needs no list", "defaults: {architecture: none}\nremoved: [dc/cluster-02, other/cluster-01]\nclusters: [{key: dc/cluster-01, vmDatastores: [shared]}]", ""},
		{"two hosts with mixed storage and an NFS mount fault", strings.Replace(none, "architecture: none", "architecture: none, hosts: 2", 1), ""},
		{"one host", strings.Replace(none, "architecture: none", "architecture: none, hosts: 1", 1), "hosts must be at least 2"},
		{"two after removal", strings.Replace(none, "architecture: none", "architecture: none, hosts: 3, removedHosts: [2]", 1), ""},
		{"one after removal", strings.Replace(none, "architecture: none", "architecture: none, hosts: 3, removedHosts: [1, 2]", 1), "removedHosts leaves fewer than 2"},
		{"vary two with no-vSAN defaults", "defaults: {architecture: none, vmDatastores: [shared]}\nvary: {hosts: [2], threads: [16], vmsPerHost: {min: 1, max: 2}}", ""},
		{"vary one with no-vSAN defaults", "defaults: {architecture: none, vmDatastores: [shared]}\nvary: {hosts: [1]}", "vary.hosts values must be at least 2"},
		{"vary two with ESA defaults", none + "vary: {hosts: [2]}", "vary.hosts values must be at least 3"},
		{"ESA override needs three after a draw", "defaults: {architecture: none, vmDatastores: [shared]}\nvary: {hosts: [2]}\nclusters: [{key: dc/cluster-01, architecture: esa}]", "hosts must be at least 3"},
		{"ESA override can use a draw to reach three", "defaults: {architecture: none, vmDatastores: [shared], hosts: 2}\nvary: {hosts: [3]}\nclusters: [{key: dc/cluster-01, architecture: esa}]", ""},
		{"vary claimed devices", none + "vary: {claimedDevices: [1]}", "vary.claimedDevices: this setting requires vSAN"},
		{"vary DOM worlds", none + "vary: {domWorlds: {min: 0, max: 0}}", "vary.domWorlds: this setting requires vSAN"},
		{"shared hardware settings are allowed", none + "defaults: {dedup: true, compression: true, host: {claimedDevices: 2, domWorlds: 10, vsanPnics: 3}}", ""},
		{"false stats primary", strings.Replace(none, "architecture: none", "architecture: none, statsPrimary: false", 1), "statsPrimary: false requires vSAN"},
		{"inherited false stats primary", none + "defaults: {statsPrimary: false}", "statsPrimary: false requires vSAN"},
		{"true stats primary", strings.Replace(none, "architecture: none", "architecture: none, statsPrimary: true", 1), ""},
		{"perfdown", none + "conditions: [{kind: perfdown, clusters: [dc/cluster-01]}]", "conditions[0]: this setting requires vSAN"},
		{"global performance slowness", none + "conditions: [{kind: slow, which: perf, fixedMs: 20}]", "conditions[0]: this setting requires vSAN"},
		{"family condition", none + "conditions: [{kind: timeout, which: one, family: host-cpu, clusters: [dc/cluster-01]}]", "conditions[0]: this setting requires vSAN"},
		{"method condition", none + "conditions: [{kind: error, which: method, method: QueryVsanManagedDisks, clusters: [dc/cluster-01]}]", "conditions[0]: this setting requires vSAN"},
		{"inventory slowness", none + "conditions: [{kind: slow, which: inv, fixedMs: 20, clusters: [dc/cluster-01]}]", ""},
		{"condition on vSAN cluster", none + "conditions: [{kind: perfdown, clusters: [dc/cluster-02]}]", ""},
		{"legacy family fault", none + "faults: [{family: host-cpu, fault: system-error}]", "faults[0]: this setting requires vSAN"},
		{"legacy method fault", none + "faults: [{method: QueryVsanManagedDisks, fault: system-error, clusters: [dc/cluster-01]}]", "faults[0]: this setting requires vSAN"},
		{"legacy fault on vSAN cluster", none + "faults: [{family: host-cpu, fault: system-error, clusters: [dc/cluster-02]}]", ""},
		{"legacy performance latency", none + "latency: {perfQuery: {fixedMs: 20}}", "latency.perfQuery: this setting requires vSAN"},
		{"legacy family latency", none + "latency: {families: {host-cpu: {fixedMs: 20}}}", "latency.families: this setting requires vSAN"},
		{"SDK latency", none + "latency: {sdk: {fixedMs: 20}}", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, err := Parse([]byte(noVSANStorage + tc.settings + "\n"))
			if tc.problem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("got %v, want %q", err, tc.problem)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := sc.Validate(); err != nil {
				t.Fatalf("revalidation: %v", err)
			}
		})
	}
}

func TestRemovingVMStorageFromScenarioFailsValidation(t *testing.T) {
	sc, err := Parse([]byte(noVSANStorage + "clusters: [{key: dc/cluster-01, architecture: none, vmDatastores: [scoped, lun]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	sc.Datacenters[0].NFS = sc.Datacenters[0].NFS[:1]
	if err := sc.Validate(); err == nil || !strings.Contains(err.Error(), "clusters[dc/cluster-01]: vmDatastores: \"scoped\"") {
		t.Fatalf("NFS removal: %v", err)
	}
	sc.Clusters[0].VMDatastores = []string{"lun"}
	sc.Datacenters[0].ISCSI = nil
	if err := sc.Validate(); err == nil || !strings.Contains(err.Error(), "clusters[dc/cluster-01]: vmDatastores: \"lun\"") {
		t.Fatalf("LUN removal: %v", err)
	}
}

func TestNoVSANDocumentRoundTrip(t *testing.T) {
	sc, err := Parse([]byte(noVSANStorage + `defaults: {architecture: none, vmDatastores: [shared]}
clusters:
  - {key: dc/cluster-01, architecture: none, vmDatastores: [lun, scoped]}
  - {key: dc/cluster-02, architecture: osa}
`))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Document(sc, nil)
	if err != nil {
		t.Fatal(err)
	}
	back, _, problems := ReadDocument(doc)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	if err := back.Validate(); err != nil {
		t.Fatal(err)
	}
	if jsonOf(t, back) != jsonOf(t, sc) {
		t.Fatalf("document changed the scenario:\n%s", doc)
	}
	for key, want := range map[string][]string{
		"dc/cluster-01": {"lun", "scoped"}, "dc/cluster-02": nil, "other/cluster-01": {"shared"},
	} {
		if got := back.Resolve(key, ClusterSpec{}).VMDatastores; !slices.Equal(got, want) {
			t.Errorf("%s: resolved vmDatastores = %v, want %v", key, got, want)
		}
	}
}
