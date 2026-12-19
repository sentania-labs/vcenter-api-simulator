# Development

For people changing the simulator. If you only want to use it, start with the
[README](../README.md).

## How it is built

The simulator is a Go service on [govmomi vcsim](https://github.com/vmware/govmomi/tree/main/vcsim).
vcsim serves `/sdk`. An out-of-tree handler serves `/vsanHealth`. Both share
one session store and one model of the environment.

| Part | Package | What it does |
|---|---|---|
| Topology | `internal/scenario`, `internal/topology` | Turns the [scenario file](SCENARIO.md) into one model of datacenters, clusters, hosts, VMs and storage. Each generated cluster draws its own counts from the seed |
| Identity registry | `internal/registry` | The registry in `console.json` maps each entity's key to a serial that is never reused. UUIDs are UUID v5 of (seed, kind, serial). MoRefs are reserved the same way |
| vCenter | `internal/sim` | Builds the vcsim inventory in registry order and shapes properties after a trimmed capture of a real vCenter 9.1.1. Enforces accounts. Answers the REST, lookup, sign-on, token and license requests |
| vSAN and performance | `internal/vsanhealth`, `internal/perf`, `internal/catalog` | Performance values are a pure function of (telemetry seed, entity, counter, time bucket) inside the range the capture showed. Nothing is stored per sample |
| Sign-on key | `internal/signon` | The RSA key the token service signs with. Made on first use |
| Activity | `internal/life`, `internal/sim/life.go`, `internal/control/life.go` | An engine that decides from the seed what happens each minute. It acts on the running vCenter in place through a small interface, and records the events and tasks a real vCenter records |
| Control | `internal/control`, `internal/activity` | Owns the served scenario, the running vCenter, the request log, the connected tools and the scheduled changes |
| Console | `internal/admin` | The JSON API and the embedded console (the Lattice design system), on its own address |
| Request capture | `internal/querylog` | The unanswered list and the rotated full log. Removes credentials before anything is kept |

Every console change is a task (`internal/control/task*.go`). One function plans
it from the form's values and produces both the sentences shown as "What will
happen" and the change itself, so a screen cannot promise one thing and do
another. A change to clusters, hosts, storage or versions builds a new vCenter
next to the running one and swaps them. Slowness and faults, users, the
certificate, idle sign-out, licensing and Activity change the running vCenter in
place.

`activity.Classify` gives each request exactly one reason for the way it was
answered (answered, empty, refused as a real vCenter refuses it, failed by a
fault you switched on, paused, sign-in refused, or unknown). The Requests
screen, Home and request capture are all counted from it.

## Rules the code keeps

- **No invented API.** An operation the simulator cannot answer returns the
  fault a real vCenter would, not a fake success. Shapes come from captures of
  a real vCenter 9.1.1 (`fixtures/live`, sanitized) and are checked with the
  client libraries a collector uses.
- **Identities are stable.** A restart, a console change and a removal keep the
  identity of everything that remains. Only a new seed with `-regenerate`, or
  "Replace everything with a new environment", changes them.
- **Same inputs, same output.** The same seed and settings give the same
  inventory, values and Activity.
- **No secrets and no real inventory in the repository.** Fixtures are
  sanitized and reviewed before they are committed. Live probes (`tools/probe`)
  are read-only and need a credential source the owner approves.

## Checks

| Check | How | Where it runs |
|---|---|---|
| Contract and behaviour: captured requests replayed against the simulator, identities across `/sdk` and `/vsanHealth`, scenarios, restart stability, accounts, faults and latency, the console's tasks and screens, Activity, licensing and sign-on, request capture and redaction | `go test ./...` | CI `go` job |
| A plain vSphere client (govc): connect, refuse a wrong password, list clusters, hosts and VMs, compare counts, restart on the same data and compare every identity | `tools/smoke/smoke.sh` | CI `smoke` job |
| Chart: `helm lint --strict` with each `charts/vcenter-api-simulator/ci/*-values.yaml`, [`test.sh`](../charts/vcenter-api-simulator/test.sh) (default ingress paths, image tag, install notes), `helm template`, `kubeconform` | `.github/workflows/package.yml` | CI `chart` job |
| Image: build, label, non-root check, `docker compose` boot, then PowerCLI ([`smoke.ps1`](../tools/smoke/smoke.ps1)): `Connect-VIServer`, `Get-VMHost`, `Get-VM`, wrong password refused | PowerCLI on `pwsh` | CI `image` job |
| Chart install in a disposable kind cluster: default values, the smoke through the Service, the certificate unchanged across a pod restart, an upgrade to `tls.existingSecret` | [`tools/smoke/helm-kind.sh`](../tools/smoke/helm-kind.sh) | By hand (needs `kind`, `helm`, `kubectl`, `openssl`, Docker, `pwsh`) |
| Build time and live heap at 1,200 hosts and at 5,000 VMs | `VCSIM_BUILD_COST=1 go test ./internal/sim -run TestBuildCost -v` | By hand |
| A week of Activity at the large size | `VCSIM_LARGE=7 go test ./internal/control -run TestActivityADayAtTheLargeSize -v` | By hand. Builds 5,009 VMs. [Numbers](sizing.md#measurements) |
| A property collector subscription across the large size, two simulated hours of Activity | `VCSIM_LARGE_UPDATES=1 go test ./internal/control -run TestActivityLargePropertyStream -v` | By hand. Builds 5,009 VMs |
| The reference pack's collector and `mp-test` against every cluster of a scenario | `tools/mp-harness/harness.py`, `tools/mp-harness/mp_test_run.py` | Manual `mp-acceptance` workflow |
| The read-only vCenter walk against the built simulator | `python3 tools/probe/test_probe.py` | CI `tools` job. See [`tools/probe/README.md`](../tools/probe/README.md) |
| Scale replay: the projections and one pass of the four-host scenario | `python3 tools/bench/test_bench.py` | CI `tools` job |
| Scale replay at size | `tools/bench/bench.py` | By hand. See [`tools/bench/README.md`](../tools/bench/README.md) |

Locally, with govc installed:

```sh
tools/smoke/smoke.sh                                   # the ten-cluster scenario
tools/smoke/smoke.sh --scenario examples/scenarios/phase1.yaml
pwsh tools/smoke/smoke.ps1 -Server 127.0.0.1 -Port 8443 -Install -User <username> -Password <password>
```

Shared storage. [`storage.yaml`](../examples/scenarios/storage.yaml) has shared
NFS and iSCSI datastores, an inaccessible NFS mount, an all-paths-down LUN on
one host and a near-full datastore. The govc smoke:

```sh
tools/smoke/smoke.sh --scenario examples/scenarios/storage.yaml --storage
```

For PowerCLI, start the simulator on that scenario with an account
(`VCSIM_USERNAME` and `VCSIM_PASSWORD`; there is no default password), then:

```sh
pwsh tools/smoke/smoke.ps1 -Server 127.0.0.1 -Port 8443 -Storage -User <username> -Password <password>
```

Both check datastore and host storage reads and the host fault. They do not
show that a real storage system or an Operations pack has been exercised.

The pack harness needs the reference pack checked out at
`af976fb9fe97bbac2fd94b666a3f79aa12656f2a` of `sentania-labs/vsanhostmetrics`,
Python 3.12 (the Operations SDK 1.3.1 does not install on 3.13 or newer), and
a simulator bound to `0.0.0.0`, because `mp-test` reaches it through the Docker
bridge. See the comments at the top of each script for the arguments.

Console screens are tested by `node --test` on `internal/admin/ui/js/console.test.mjs`,
which `go test` runs when node is installed. A change to a console screen is
walked by someone who did not write it, in the running app, doing the real job
start to finish: reading each screen once, without opening collapsed sections,
long scrolling or guessing a value, and able to tell afterwards that it worked.
Screenshots of the current screens are in [console](console/README.md).

### Temporary files

The simulated vCenter keeps a directory tree per datastore under the
temporary directory (`TMPDIR`), a few hundred files for the smallest
inventory. Nothing may be left there:

- The simulator keeps all of it in one directory, `vcsimulator-<id>`, named
  for its data directory. It removes the directory when it stops (on an
  error, `SIGINT` or `SIGTERM`, during start-up as well). On unix, a killed
  process leaves that one directory, and the next start on the same data
  directory empties and reuses it. A second simulator started on a data
  directory that is in use gets a sibling, `vcsimulator-<id>-<random>`; when
  that one is killed, the next start on the data directory removes it. A
  directory is only ever removed under a lock that shows its process is gone,
  and nothing else in the temporary directory is touched. On other platforms
  there is no such lock: every start gets its own directory, and a killed
  process leaves it behind for good.
- A test package that builds a simulator has
  `func TestMain(m *testing.M) { leaktest.Main(m) }`
  ([`internal/leaktest`](../internal/leaktest/leaktest.go)). The package's
  tests then fail if one of them leaves anything in the temporary directory,
  and on unix an interrupted or timed-out run leaves at most one directory,
  which the next run of that package empties (elsewhere each such run leaves
  its own). Close what a test builds with
  `t.Cleanup(s.Close)` and write files under `t.TempDir()`.

### Repeating the Operations check

Use a development Operations instance and a credential source its owner
approves. Keep Operations credentials and tokens in the process environment,
never in a transcript, scenario or pull request. Use placeholder credentials for
the simulator. Run a pinned simulator image on a host the collector can reach,
on `examples/scenarios/phase1.yaml` with a persistent data volume (it holds the
registry and the certificate). Snapshot the adapter inventory first, then add
exactly one `VsanHostMetrics` adapter:

| Setting | Value |
|---|---|
| Endpoint | The simulator's host and port, reachable from the collector |
| Collection interval | Five minutes |
| `metric_scope` | `all` |
| `attach_to_vcenter` | `false`, so the entities stand alone |
| `container_memory_limit` | `1024` (MiB) |
| `verify_certs` | `false` for the first controlled-lab run |
| Credential | `vsan_vc_credential` with simulator-only placeholders (`vcenter_username`, `vcenter_password` in 2.0.0) |

Check for an existing adapter of the same name before creating one, and do not
blindly retry a timed-out creation. Assert, from the Suite API:

- The adapter (`/suite-api/api/adapters/{id}`) and its resources
  (`/adapters/{id}/resources`, following pagination) match the simulated
  entities and kinds, all `DATA_RECEIVING`.
- `/resources/stats/latest` for only the simulator's resource ids, with
  `maxSamples=3` and `currentOnly=false` (Operations refuses several samples
  with `currentOnly=true`), has the expected metric keys at two distinct
  collection timestamps.
- `POST /resources/bulk/relationships` for `PARENT` and for `CHILD` returns
  nothing, since the entities are standalone.
- Two nonempty collection cycles show the same resource ids and metric keys,
  with advancing timestamps. Discovery alone is not enough.
- The adapter inventory is unchanged apart from the one new adapter.

Leave the adapter and simulator running for inspection. Remove them only when
the owner authorizes it: delete only that adapter, decide whether to keep its
collected resources, delete its dedicated credential only when no adapter uses
it, and keep the data volume unless resetting identities and the certificate is
intended.

## What has been checked

Against VCF Operations, on 2026-11-07, with simulator v0.2.0, Operations 9.1.1.0
(build 25795063) and the installed vSAN Host Metrics 2.0.0 pack, which brings
its own collector:

| Assertion | Observed |
|---|---|
| Simulated entities / resource kinds | 240 / 41, the exact expected sets |
| Resources including the adapter instance | 241, all `DATA_RECEIVING` |
| Expected / ingested metric series | 5,321 / 5,321 on each cycle |
| Resource IDs and metric keys | Unchanged between two cycles |
| Source values against what was ingested | All 10,642 match within `1e-6` |
| Metric series that changed between cycles | 2,621 |
| Existing adapter configurations | All 26 unchanged. One simulator adapter added |

The pack's adapter was attached with `attach_to_vcenter` off, so the entities
stand alone. Native-vCenter attachment, scale, certificate verification from
the collector and restart under an active adapter were not tried.

**Not run, at any simulator version:** the built-in vCenter adapter of Operations 9.1.1 collecting from the
simulator. The simulator answers every request in the license chain, and these
were run against its answers with the adapter's own Java client classes:
lookup, license login and asset parsing, sign-on admin construction, the
licensing-group check, the inventory property collector (all 5,231 objects of
the large inventory, three full syncs), standard performance (879,322 series
decoded), vStats queries and streams, tags and appliance reads. The remaining
proof is starting the adapter on a development Operations instance
([#14](https://github.com/sentania-labs/vcenter-api-simulator/issues/14)).

Version surfaces (the `smoke` job, `smoke.sh --scenario examples/scenarios/ten-clusters.yaml --powercli`):

| Preset | Client | Asserts |
|---|---|---|
| 8.0 Update 3 | govc, REST, `/sdk/vsanServiceVersions.xml` | vCenter 8.0.3 build 24022515, API 8.0.3.0; every host 8.0.3 build 24022510; REST `8.0.3.00000`; vSAN namespace 8.0.0.4 |
| 9.1.1 | the same | vCenter 9.1.1 build 25784172, API 9.1.1.0; every host build 25782009; REST `9.1.1.0100`; vSAN namespace 9.1.1.0 |
| 9.0 vCenter with an 8.0 Update 3 cluster holding one 9.0 host (`tools/smoke/versions.yaml`) | govc and PowerCLI | vCenter 9.0.0 build 24755230; each host's own version and API version |

The vSAN namespace for 8.0 Update 3 is inferred from the order of the 9.1.1
capture and has not been checked on a real 8.0 Update 3 vCenter. The REST host
list has no product version, so host versions are checked through `/sdk`.

The simulator's answers have not been compared with a live vCenter beyond the
read-only captures the fixtures come from.

## Working on it

Changes go through the lab's delivery pipeline: build, independent self-review,
fix findings, pull request, external review, fix findings, green CI, merge, tag.
Break large changes into reviewable pull requests and put the evidence in the
description. Do not describe expected scale as measured scale.

## Patched dependency

Go dependencies are checked into `vendor/` using `go mod vendor`, pinned by
`go.mod`, `go.sum`, and `vendor/modules.txt`. Normal Go commands and the Docker
build use this tree. Do not build with `-mod=mod` or `-mod=readonly`: those modes
bypass the local fix.

There are seven functional local dependency changes in govmomi v0.56.2, and a
list of later collector fixes after them. The
second is in `simulator/virtual_machine.go`: a `StorageOverridden` field on
`VirtualMachine` that makes `updateStorage` and `RefreshStorageInfo` return
early, so a client's refresh leaves the modelled VM storage figures and layout
file sizes alone instead of recomputing a few KB from vcsim's dummy files. On
an upgrade, reapply it and run `TestDatastoreUsageFollowsVMStorage`. The first is in
`simulator/property_collector.go`, in `retrieveResult.selectSet`: check
`TraversalSpec.Type` before reading its path, accepting anonymous embedded
managed-object base types as well as the concrete type. This prevents a
`ComputeResource.resourcePool` traversal from following a VM's unrelated
`resourcePool` property. No module-cache files are modified. On a dependency
upgrade, regenerate the vendor tree, format it with `gofmt -w vendor` (the
repository formatting check includes vendored sources), reapply this check if
upstream still needs it, and run `TestTraversalType` and
`TestTraversalSnapshotValues` along with the normal checks. The snapshot test compares full object membership and decoded
property values (excluding only `Datastore.info.timestamp`, asserted present
on both sides because it records read time) with an independent ContainerView
for both paged retrieval and
streamed snapshots; it also passes on unpatched v0.56.2.

The third is in `simulator/property_collector.go` and
`simulator/property_filter.go`: the wait loop of `WaitForUpdatesEx` re-collected
every filter of the collector for every update it took, once per filter, and
looked at its deadline only between rounds, so a `maxWaitSeconds` 3 wait ran for
minutes while the inventory changed. `apply`'s loop body is now
`applyFilter`; each round collects a filter at most once, and only when
`PropertyFilter.mayGain` says the round's updates can have added objects to it
(a filter whose every root is a ListView followed only through `view` gains
only when one of those views changes or an object they list is created, or
when a create or change comes while one of those views no longer exists, so
that collecting reports `ManagedObjectNotFound` as before; any other filter
gains from any create or change, as before); `update` reports a resync, and no
longer collects and discards the filter itself, so that a resynced filter is
collected once, for its enters; and a round does not start once the deadline
has passed or the wait was cancelled. On an upgrade, reapply it if
upstream still needs it and run the `TestWaitCost` tests (the ContainerView and
folder-traversal sequence in `internal/sim/testdata/wait_cost_sequence.txt` was
recorded on the unpatched code) and the `TestVersions` and `TestListView` tests.

The fourth keeps vcsim's files inside the instance's temporary directory, in
`simulator/datastore.go`, `simulator/registry.go`, `simulator/virtual_machine.go`,
`simulator/host_datastore_system.go`, `simulator/simulator.go` and
`simulator/task.go`. The simulator
sets the new `Registry.FileRoot` to the instance's temporary directory.
`Datastore.resolve` joins every datastore path through `Datastore.join`, which
cleans the path from the datastore's root, so a `..` stops at the root, and
`Registry.confine` places a root outside `FileRoot` under
`FileRoot/datastore-files`. That covers the display form the simulator shows
in `summary.url` (`ds:///vmfs/volumes/<id>/`, which vcsim uses as the
directory and upstream resolves against the working directory) and any
directory a datastore is given later. `VirtualMachine.createFile` cleans the
file name it joins (made from the VM's name, which a client sets), and
`createVsanDatastore` makes its directory under `FileRoot` whatever the
datacenter is called or `vcsim.home` says. `DatastoreDir` exposes a
datastore's directory to tests. Searching a generated datastore still answers
`FileNotFound`, as before. The new `Service.NoFileRoutes` leaves vcsim's
unauthenticated `/folder`, `/guestFile`, `/nfc` and `/about` routes off its
mux, and `Service.ConfigureServer` lets the simulator give vcsim's loopback
listener the API listener's guard and timeouts. `Registry.HandlerFaultString`
gives a fault from the dispatch hook the text a vCenter sends with it.
`Registry.showFile` names the file in a file fault, as `Service.call` answers
it and as a task records it, by its datastore path (`[ds] dir/file`) rather
than where the simulator keeps it on the host. A wait ending when its client
disconnects is the collector fix "A wait ends with its request and its
session" below. On an upgrade, reapply these, list every `os.` call in `simulator/` that takes a
path and check each is built from `Datastore.resolve`, a confined name or a
startup path, and run `TestDatastorePathStaysInsideDatastore`,
`TestEntityNamesStayInsideDatastore`, `TestUnservedPathsAreNotFound`,
`TestLoopbackListenerLimits`, `TestRefusalsAnswerAsVCenter`,
`TestFileFaultsNameDatastorePaths`, `TestWaitEndsWhenClientLeaves` and
`TestPaddedWaitsHoldNothing`.

The fifth is in `simulator/container.go`: container backing is off unless the
environment sets `VCSIM_CONTAINER_BACKING=1`. Until then `create`,
`createVolume`, `createBridge`, `copyToGuest` and `copyFromGuest` return an
error before they run `docker` or a shell, so a `RUN.container` setting that
reaches a VM by any path runs nothing. The simulator never sets the switch.
On an upgrade, reapply it, check for new `exec.Command` call sites in
`simulator/`, and run `TestRunOptionsNeverReachAShell`.

The simulator refuses the rest in vcsim's own dispatch hook, the upstream
`Registry.Handler` field, which needs no local change: `internal/sim/deny.go`
refuses the passwordless logins (`LoginByToken`, `LoginBySSPI`, the extension
logins and `ImpersonateUser`), the file, virtual disk, vStorage, NFC lease,
OVF, guest operations, datastore-creation and host-adding methods, and any
option a client sends whose key begins `RUN.`, `guestinfo.` or `vcsim.`. A call
without a session is left to vcsim, which answers `NotAuthenticated`. On an
upgrade, compare the method lists there with vcsim's new methods and run
`TestPasswordlessLoginsRefused`, `TestFileManagersRefused`,
`TestOvfManagerRefused` and `TestAddHostRefused`.

Later fixes to the vendored property collector, one entry each. On an upgrade,
reapply each if upstream still needs it and run the tests it names:

- **A new filter is collected by the next wait**
  (`simulator/property_collector.go`, `simulator/property_filter.go`).
  `PropertyFilter.uncollected` is set by `CreateFilter` and cleared by
  `applyFilter` once a collection succeeds. The wait loop runs a round when a
  filter is uncollected, even with no inventory change, and collects that
  filter whatever `mayGain` says. Test: `TestNewListViewFilterIsCollected`.
- **Each session's default collector listens for itself**
  (`simulator/property_collector.go`, `simulator/session_manager.go`). Every
  session has its own instance of the default collector under one reference,
  and the registry keys update listeners by reference, so the last session to
  synchronize took the listener from the others. A collector now registers
  through `Listen` and `Unlisten` as a `collectorListener`, whose key for the
  default collector also carries the session key. `Logout` and
  `TerminateSession` remove that listener. Test:
  `TestDefaultCollectorsListenPerSession`.
- **Concurrent waits on one collector**
  (`simulator/property_collector.go`, `simulator/property_filter.go`). Waits
  read and wrote `pending`, the filter list and the filters' sent objects
  without a lock, overwrote one shared cancel func, and panicked on a listed
  filter that had been destroyed. Now `PropertyCollector.round` serializes
  the pending pages, the first collection and each round of the wait loop
  (`takePending`, `waitRound`; never held while a wait sleeps), so a page goes
  to one wait only. `mu` guards the filter list's writers (`CreateFilter`,
  `DestroyPropertyFilter`, `Filters`, `RenameFilter`). `ownFilters` skips a
  listed filter that is gone or belongs to another collector. Every wait
  registers its own cancel (`addCancel`), and `CancelWaitForUpdates` cancels
  all of them. Tests, with `-race`: `TestReviewConcurrentCollectorRace`,
  `TestConcurrentContinuationsShareNoPage`, `TestConcurrentFirstWaits`.
- **A full last page ends the set** (`simulator/property_collector.go`,
  `pageUpdateSet`). A set whose objects filled a page exactly was answered
  as truncated, and the next wait got a page with no objects. The set is now
  split only when objects remain, and a page that is full at a filter
  boundary does not carry the next filter with no objects. Tests:
  `TestFullLastPageEndsTheSet`, `TestVersions`.
- **Continuation tokens belong to their collector**
  (`simulator/property_collector.go`). The pages a paged retrieval left
  behind were kept for the whole process by token alone, until someone
  continued them: another session could continue a retrieval, and an
  abandoned one was never released. Each `PropertyCollector` now keeps its
  own pages (`storePage`, `takePage`), so they are scoped to the session and
  collector and go with them. `CancelRetrievePropertiesEx` is implemented. A
  collector keeps `RetrieveTokenLimit` (32) tokens, the oldest ending first,
  and an unused token ends after ten minutes (`SetRetrieveTokenLifetime`
  shortens that for a test). Test: `TestRetrievalTokensAreScoped`.
- **A wait ends with its request and its session**
  (`simulator/property_collector.go`, `WaitForUpdatesEx`). The wait loop ran
  on the background context, so an incremental wait went on, ticking every
  20 ms, after its client had disconnected and logged out. Its context is now
  a child of the caller's `Context` and ends with the HTTP request, and the
  loop answers `RequestCanceled` once the request's session is gone (the
  fault the API documents for a session closed after the call was received;
  `internal/sim` answers a parked wait the same way). A wait
  ended by its context answers without an update. `internal/sim` passes a
  context that also ends when the simulator closes (`untilClosed`). Test:
  `TestIncrementalWaitEndsWithItsOwner`.
- **A wait that ended takes no page** (`simulator/property_collector.go`,
  `firstRound`, `waitRound`). A wait could lose its client, or pass its
  deadline, while it queued for `round`, and then took the pending page or
  the updates that the next live wait should have had. Both rounds now check
  the wait's context and its request (`waitEnded`) after they get the lock.
  `SetWaitRoundHook` lets a test hold a wait just before it queues. Test:
  `TestEndedWaitTakesNoPage`.
- **A filter's fault costs the other filters nothing**
  (`simulator/property_collector.go`, `simulator/property_filter.go`). A
  fault in one filter discards the round's answer, but the filters before it
  had marked their objects sent and the round's updates were dropped.
  `roundUndo` records what a round marks (`applyFilter`, `PropertyFilter.update`,
  a leave) and takes it back on a fault, and `waitRound` puts the updates
  back. Test: `TestFilterFaultLosesNoUpdate`.
- **Listeners end with their session**
  (`simulator/session_manager.go`, `simulator/property_collector.go`).
  `Logout` and `TerminateSession` (which the idle sign-out in `internal/sim`
  uses) share `endSession`: it forgets the session and then removes the
  listeners of its collectors and filters. `Context.AddSessionHandler`
  registers a listener only while the request's session exists, under the
  session lock, so a request that was dispatched before its session ended
  cannot add one afterwards; `Listen`, `CreateFilter` and `internal/sim`'s
  `addFilterListener` use it, and a first wait that cannot listen answers
  `RequestCanceled`. Tests: `TestResyncAfterLogoutListensToNothing`,
  `TestTerminatedSessionListensToNothing`.
- **A property read gets a copy of the filter list**
  (`simulator/property_collector.go`, `Get`; `internal/sim` returns it from
  its own `Get`). The read used the live collector and its filter slice while
  filters were created and destroyed. Test, with `-race`:
  `TestFilterPropertyReadDuringChurn`.
- **Waits read an edit made in place whole, and hear of it**
  (`simulator/registry.go`, `simulator/property_collector.go`,
  `simulator/property_filter.go`). Four parts. `Registry.RoundGate`, when
  set, is a lock each round of a wait holds while it collects
  (`holdRoundGate` in `firstRound` and `waitRound`, after `round`);
  `internal/sim` sets it to its request gate, so a round never reads what an
  edit made in place has half made, and the wait goes on meanwhile.
  `Registry.Notify` tells listeners of changes already made without applying
  them: `Update` applies each change first, which replaces every pointer it
  assigns with a copy and breaks what points into the object.
  A filter's resync (when a root with a selection set changes, such as a
  datacenter whose datastore list grows) entered every object again but
  forgot the ones it no longer reached, so a removed object never left:
  `PropertyFilter.update` now returns what the filter had sent, and
  `waitRound` sends a leave for each object of it the resync no longer
  reaches. A reference can also leave and come back within one round (a
  host removed and one added in its place gets its VMs' references again):
  `waitRound` sends such a reference's leave before the enter that brings
  it back, judged against what the filter had sent before any resync, and
  drops the changes queued for it before it last left; other leaves go
  out as before, after their object's changes. Resync otherwise behaves as
  upstream, entering again the objects a client already holds. Tests:
  `TestInPlaceEditsReachWaitingTools`, `TestReusedReferenceLeavesBeforeItEnters`
  (paged and not; in `internal/control`), `TestListViewMixedFilter`,
  `TestWaitCostContainerAndFolderSequence`.
- **A filter's own object can be removed** (`simulator/property_filter.go`
  `collect`, `simulator/property_collector.go` `CreateFilter`). Upstream
  checked a filter's objects only when it collected them, with the spec's
  `reportMissingObjectsInResults`: once an object a filter was rooted at
  was removed, every later wait on the collector faulted with
  `ManagedObjectNotFound` and never delivered the object's leave, and the
  collector's other filters could not advance. The flag now governs
  creation, as in the SDK: `CreateFilter` faults for an object that does not
  exist unless the flag is set. Later, an inventory object the server
  removed is skipped and its leave goes out; a view the client itself
  destroyed still faults the wait. Tests:
  `TestFilterOnARemovedObjectHearsItLeave` (in `internal/control`),
  `TestFilterFaultLosesNoUpdate`.
- **Views agree with the inventory after an edit made in place**
  (`simulator/view_manager.go`, `ReconcileViews`). A container view hears
  of an object when it is put, which can be before it is linked under the
  view's container, and never of the later link; a list view never hears
  that an object it lists was removed. `ReconcileViews`, which
  `internal/sim` calls once an edit is whole, keeps each container view's
  members still under its container in order and adds those it lacks, and
  drops from each list view the objects that are gone, telling their
  listeners. Test: `TestViewsFollowAnInPlaceEdit` (in `internal/control`).
- **Unused tokens expire on an idle collector**
  (`simulator/property_collector.go`, `sweepLater`). Expired pages were only
  dropped by the collector's next retrieval call. A timer per collector, set
  when a page is stored, now drops them. Test:
  `TestAbandonedRetrievalIsReleased`.

The sixth functional change is in `simulator/copy.go`, a new file, with its
callers in `simulator/host_system.go` (`NewHostSystem`) and
`simulator/virtual_machine.go` (`addDefaultDevices`). A new host copied its
config template, and a new VM the default device list, with `deepCopy`: an XML
encode and decode, about 4.5 ms for a host's config (8.5 ms where issue 116
measured it) and half the time of a host-heavy build. `copyDirect` makes the
same copy in memory by reflection, in about 0.1 ms. It is a deep copy: every
pointer, slice, map and interface value in the result is new, and only strings
and `time.Time` values, which nothing can change in place, are taken as they
are. It gives what the XML round trip gave for these templates, value for
value, including a nil slice where the source had an empty one. In
`NewHostSystem` the advanced options are now copied into a slice of their own
and appended. The decoder used to append only the first option of the
reference list, which has one. The other `deepCopy` callers (a snapshot's
config, `CloneVM`, `Checkpoint`, the in-process round trip, the collector's
result) copy values a client or the model produced, not a template, and still
go through XML. On an upgrade, reapply it and run `TestBuildMatchesGolden`,
`TestBuiltObjectsShareNoMemory` and `TestChangingOneObjectChangesNoOther`.

The seventh is in `simulator/task_manager.go`: `TaskManager.ForgetHistory`
empties the task history, which vcsim does not expose. The builder removes the
Task objects of its own creation calls when the build ends, and calls it so
that the history lists no entry whose `TaskInfo.task` cannot be read. On an
upgrade, reapply it and run `TestTaskHistoryNamesOnlyReadableTasks` and
`TestToolTaskAfterBuild`.

`TestBuildMatchesGolden` compares every property of every object of three
example scenarios, read as a client reads them, with digests recorded at
v0.7.2 (`internal/sim/testdata/build-golden`). A change that alters what a
build serves fails it. When the change is meant, regenerate the files with
`go test ./internal/sim -run TestBuildMatchesGolden -update-build-golden` and
say in the pull request which objects changed. `VCSIM_BUILD_DUMP=<dir>` makes
the test write every property as text, to diff two builds.

View re-entry (a ListView filter still collects its whole view when the view
changes) remains a separate follow-up.
